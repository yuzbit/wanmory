package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/db"
)

func TestHostDeleted(t *testing.T) {
	p := hostPeople{Last: 5, Users: []hostPerson{{ID: "1"}, {ID: "7"}}}
	for id, want := range map[string]bool{"1": false, "2": true, "5": true, "6": false, "7": false, "0": false, "x": false} {
		if p.deleted(id) != want {
			t.Errorf("%s 是不是删掉了：应该是 %v", id, want)
		}
	}
	if (hostPeople{Last: 5}).deleted("2") {
		t.Error("一个人都没有的回答不能当真")
	}
}

// 成员跟着 YesNAS 的账号加、改名、停用、删。要真的数据库（WANMORY_TEST_DATABASE_URL，用一个空的库），没有就跳过
func TestHostMembers(t *testing.T) {
	url := os.Getenv("WANMORY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("没有测试数据库")
	}
	ctx := t.Context()
	conn, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var people hostPeople
	status := http.StatusOK
	nas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/webapps/photos/members" || r.Header.Get("X-Import-Token") != "tok" {
			t.Errorf("问得不对：%s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(people)
	}))
	defer nas.Close()
	s := NewService(conn)
	if err := s.SeedHostSSO(ctx, nas.URL, "id", "secret"); err != nil {
		t.Fatal(err)
	}
	var left []uuid.UUID
	s.SetHostMembers(nas.URL, "tok", func(_ context.Context, id uuid.UUID) error { left = append(left, id); return nil })
	x := uuid.NewString()[:8] // 名字不和别的测试撞上
	t.Cleanup(func() {
		_, _ = conn.Exec(`DELETE FROM users WHERE name LIKE $1`, "%"+x)
		_, _ = conn.Exec(`DELETE FROM settings WHERE key = $1`, settingSSO)
	})
	sync := func(last int64, list ...hostPerson) string {
		t.Helper()
		for i := range list {
			list[i].Name += x
		}
		people = hostPeople{Users: list, Last: last}
		s.host.last = time.Time{}
		if err := s.syncHost(ctx); err != nil {
			t.Fatal(err)
		}
		all, err := s.Users(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, u := range all {
			if name, ok := strings.CutSuffix(u.Name, x); ok {
				out = append(out, name+map[bool]string{true: "*"}[u.IsAdmin]+map[bool]string{true: "-"}[u.Away]+map[bool]string{false: "?"}[u.Host])
			}
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s：得到 %q，应该是 %q", what, got, want)
		}
	}
	if _, err := s.AddUser(ctx, "eve"+x, "password", false); err != nil {
		t.Fatal(err)
	}
	boss := hostPerson{ID: "1", Name: "boss", Admin: true, May: true}
	ann := hostPerson{ID: "2", Name: "ann", May: true}
	check("新加的；没给权限的不建，同名但没绑定的不碰",
		sync(4, boss, ann, hostPerson{ID: "3", Name: "bob"}, hostPerson{ID: "4", Name: "eve", May: true}), "ann boss* eve?")
	var annID uuid.UUID
	_ = conn.QueryRow(`SELECT id FROM users WHERE name = $1`, "ann"+x).Scan(&annID)
	token, err := s.newSession(ctx, annID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ann.May = false
	check("收回权限", sync(4, boss, ann), "ann- boss* eve?")
	if u, _ := s.UserBySession(ctx, token); u != nil {
		t.Error("收回权限后登录应该作废")
	}
	ann.May, ann.Name, ann.Admin = true, "anna", true
	check("又给了权限、改了名、升了管理员", sync(4, boss, ann), "anna* boss* eve?")
	boss.Admin = false
	check("降级", sync(4, boss, ann), "anna* boss eve?")
	check("编号比给过的都大：YesNAS 换了数据库，不能删", sync(1, boss), "anna*- boss eve?")
	if len(left) != 0 {
		t.Error("不该有人被删")
	}
	boss.Admin = true
	check("删掉了，又用同样的名字新建", sync(5, boss, hostPerson{ID: "5", Name: "anna", May: true}), "anna boss* eve?")
	if len(left) != 1 || left[0] != annID {
		t.Errorf("删之前应该先去掉他的来源：%v", left)
	}
	status = http.StatusUnauthorized
	check("旧版 YesNAS 没有这个接口", sync(9), "anna boss* eve?")
	status = http.StatusInternalServerError
	s.host.last = time.Time{}
	if s.syncHost(ctx) == nil {
		t.Error("YesNAS 出错时应该报错")
	}
}
