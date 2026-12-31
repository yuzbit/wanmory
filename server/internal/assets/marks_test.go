package assets

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/auth"
	"github.com/wanmory/wanmory/server/internal/db"
)

// 对别人分享的照片、相册做的事只对自己生效：删除、移出相册、收藏、星级；拍摄时间、地点改不了。
// 取消了共享的文件夹，里面的照片不再给看。要真的数据库，没有就跳过
func TestSharedIsOnlyMine(t *testing.T) {
	dsn := os.Getenv("WANMORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("没有测试数据库")
	}
	ctx := t.Context()
	conn, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(conn, nil, func(context.Context) (string, error) { return filepath.Join(root, "up"), nil }, filepath.Join(root, "thumbs"))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	user := func() *auth.User {
		u := &auth.User{ID: uuid.New()}
		u.Name = "u" + u.ID.String()[:12]
		exec(`INSERT INTO users (id, name, password_hash) VALUES ($1, $2, 'x')`, u.ID, u.Name)
		t.Cleanup(func() {
			_, _ = conn.Exec(`DELETE FROM albums WHERE owner_id = $1`, u.ID)
			_, _ = conn.Exec(`DELETE FROM assets WHERE uploaded_by = $1`, u.ID)
			_, _ = conn.Exec(`DELETE FROM users WHERE id = $1`, u.ID)
		})
		return u
	}
	owner, me, third := user(), user(), user()
	known := map[string]bool{} // 别的测试可能在同一个库里留下了全家共用的照片，不看
	put := func(by *auth.User) string {
		id := uuid.New()
		path := filepath.Join(root, id.String()+".jpg")
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO assets (id, original_path, type, mime_type, checksum, file_size, file_mtime, uploaded_by)
			VALUES ($1, $2, 'image', 'image/jpeg', $3, 1, now(), $4)`, id, path, []byte(id.String()), by.ID)
		known[id.String()] = true
		return id.String()
	}
	mux := http.NewServeMux()
	s.Routes(mux)
	call := func(who *auth.User, method, path, body string, want int, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(auth.WithUser(ctx, who)))
		if w.Code != want {
			t.Fatalf("%s %s %s：%d %s，应该是 %d", method, path, body, w.Code, w.Body, want)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	type shot struct {
		ID       string  `json:"id"`
		Favorite bool    `json:"favorite"`
		Rating   int     `json:"rating"`
		Hidden   bool    `json:"hidden"`
		Deleted  *string `json:"deleted_at"`
	}
	list := func(who *auth.User, query string) []string {
		t.Helper()
		var r struct{ Items []shot }
		call(who, "GET", "/api/assets?"+query, "", 200, &r)
		out := []string{}
		for _, a := range r.Items {
			if known[a.ID] {
				out = append(out, a.ID)
			}
		}
		return out
	}
	sees := func(what string, who *auth.User, query string, want ...string) {
		t.Helper()
		got := list(who, query)
		slices.Sort(got)
		want = slices.Clone(want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s（%s）：看到 %v，应该是 %v", what, query, got, want)
		}
	}
	ids := func(l ...string) string { b, _ := json.Marshal(l); return string(b) }

	a, b, c, mine := put(owner), put(owner), put(owner), put(me)
	var album struct {
		ID    string
		Count int
	}
	call(owner, "POST", "/api/albums", fmt.Sprintf(`{"name":"x","asset_ids":%s,"members":["%s","%s"]}`, ids(a, b, c), me.ID, third.ID), 201, &album)
	call(me, "POST", "/api/albums/"+album.ID+"/assets", `{"ids":`+ids(mine)+`}`, 200, &album)
	in := "album=" + album.ID
	for _, u := range []*auth.User{owner, me, third} {
		sees("刚分享", u, in, a, b, c, mine)
		sees("刚分享", u, "", a, b, c, mine)
	}

	// 收藏、星级各人是各人的
	var st Stats
	call(me, "GET", "/api/assets/stats", "", 200, &st)
	total := st.Total
	since := url.QueryEscape(time.Now().Add(-time.Second).Format(time.RFC3339Nano))
	var one shot
	call(me, "PATCH", "/api/assets/"+a, `{"favorite":true,"rating":4}`, 200, &one)
	if !one.Favorite || one.Rating != 4 {
		t.Errorf("我收藏了：%+v", one)
	}
	call(owner, "GET", "/api/assets/"+a, "", 200, &one)
	if one.Favorite || one.Rating != 0 {
		t.Errorf("主人那边也变了：%+v", one)
	}
	call(owner, "POST", "/api/assets/batch", `{"ids":`+ids(b)+`,"favorite":true,"rating":2}`, 200, nil)
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(mine)+`,"favorite":true}`, 200, nil)
	sees("我的收藏", me, "favorite=true&sort=favorited", a, mine)
	sees("主人的收藏", owner, "favorite=true", b)
	sees("别人的收藏", third, "favorite=true")
	sees("我的四星", me, "rating=4", a)
	sees("主人的四星", owner, "rating=4")
	call(me, "GET", "/api/assets/stats", "", 200, &st)
	if st.Favorites != 2 || st.Ratings[4] != 1 || st.Ratings[2] != 0 {
		t.Errorf("数量不对：%+v", st)
	}
	var ch struct{ Items []shot }
	call(me, "GET", "/api/assets/changes?since="+since, "", 200, &ch)
	if !slices.ContainsFunc(ch.Items, func(x shot) bool { return x.ID == a && x.Favorite }) {
		t.Errorf("增量刷新没有我的收藏：%+v", ch)
	}
	// 智能相册里的收藏按相册主人的算
	var smart struct {
		ID    string
		Count int
	}
	call(me, "POST", "/api/albums", `{"name":"s","private":true,"auto_sync":true,"rules":{"match":"all","tz":"UTC","rules":[{"field":"photo","op":"is","value":"favorite"},{"field":"rating","op":"gt","value":"3"}]}}`, 201, &smart)
	if smart.Count != 1 {
		t.Errorf("我的智能相册有 %d 张", smart.Count)
	}
	sees("我的智能相册", me, "album="+smart.ID, a)

	// 拍摄时间、地点、说明只有主人能改
	call(me, "PATCH", "/api/assets/"+a, `{"description":"x"}`, 403, nil)
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(a, mine)+`,"taken_at_shift":60}`, 403, nil)
	call(owner, "PATCH", "/api/assets/"+a, `{"description":"x"}`, 200, nil)
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(mine)+`,"taken_at_shift":60}`, 200, nil)
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(a)+`,"hidden":true}`, 403, nil)

	// 删掉别人的：只是我看不到，在我的「最近删除」里，可以恢复
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(a, mine)+`,"deleted":true}`, 200, nil)
	sees("我删了", me, "", b, c)
	sees("我删了", me, in, b, c)
	sees("我删了", me, "view=deleted", a, mine)
	sees("主人还有", owner, "", a, b, c)
	sees("主人的最近删除", owner, "view=deleted")
	sees("别人还有", third, in, a, b, c)
	call(me, "GET", "/api/assets/"+a, "", 200, &one)
	if one.Deleted == nil {
		t.Error("我打开时应该是删除了的")
	}
	call(me, "GET", "/api/assets/changes?since="+since, "", 200, &ch)
	if !slices.ContainsFunc(ch.Items, func(x shot) bool { return x.ID == a && x.Deleted != nil }) {
		t.Errorf("增量刷新没有我删掉的：%+v", ch)
	}
	call(owner, "GET", "/api/assets/"+a, "", 200, &one)
	if one.Deleted != nil || one.Hidden {
		t.Error("主人那边也删了")
	}
	call(me, "GET", "/api/assets/stats", "", 200, &st)
	if st.Deleted != 2 || st.Total != total-2 {
		t.Errorf("数量不对：%+v", st)
	}
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(a, mine)+`,"deleted":false}`, 200, nil)
	sees("我恢复了", me, "", a, b, c, mine)
	sees("收藏还在", me, "favorite=true", a, mine)

	// 移出相册：别人放的只是我看不到，自己放的真的移出去
	call(me, "POST", "/api/albums/"+album.ID+"/assets/remove", `{"ids":`+ids(b, mine)+`}`, 200, &album)
	if album.Count != 2 {
		t.Errorf("相册里我还看得到 %d 张", album.Count)
	}
	sees("我移出了", me, in, a, c)
	sees("我移出了", me, "view=deleted", b)
	sees("别人", third, in, a, b, c)
	sees("主人移出了", owner, in, a, b, c)
	call(owner, "POST", "/api/albums/"+album.ID+"/assets/remove", `{"ids":`+ids(c)+`}`, 200, nil)
	sees("主人移出了", third, in, a, b)

	// 永久删除：别人的文件不动，我这里再也没有
	var gone struct{ Deleted int }
	call(me, "POST", "/api/assets/purge", `{"all":true}`, 200, &gone)
	if gone.Deleted != 1 {
		t.Errorf("永久删除了 %d 张", gone.Deleted)
	}
	sees("永久删除后", me, "view=deleted")
	call(me, "GET", "/api/assets/"+b, "", 404, nil)
	call(me, "POST", "/api/assets/batch", `{"ids":`+ids(b)+`,"deleted":false}`, 200, nil)
	sees("找不回来", me, in, a)
	sees("主人还有", owner, in, a, b)
	if _, err := os.Stat(filepath.Join(root, b+".jpg")); err != nil {
		t.Error("主人的文件没了")
	}
	// 主人重新单独分享这一张：又有了
	call(owner, "POST", "/api/assets/share", fmt.Sprintf(`{"ids":%s,"users":["%s"]}`, ids(b), me.ID), 200, nil)
	sees("重新分享", me, in, a, b)

	// 主人删掉的，大家都没有，也不在别人的「最近删除」里
	call(owner, "POST", "/api/assets/batch", `{"ids":`+ids(b)+`,"deleted":true}`, 200, nil)
	sees("主人删了", me, "", a, mine)
	sees("主人删了", me, "view=deleted")
	sees("主人删了", owner, "view=deleted", b)
	call(me, "GET", "/api/assets/"+b, "", 404, nil)
	call(me, "GET", "/api/assets/changes?since="+since, "", 200, &ch)
	if !slices.ContainsFunc(ch.Items, func(x shot) bool { return x.ID == b && x.Hidden }) {
		t.Errorf("增量刷新没说主人删了：%+v", ch)
	}
	call(owner, "POST", "/api/assets/batch", `{"ids":`+ids(b)+`,"deleted":false}`, 200, nil)

	// 删掉别人的整个相册：只是我没有了，只在里面分享给我的照片也没有了
	albums := func(who *auth.User) (n int) {
		t.Helper()
		var l []struct{ ID string }
		call(who, "GET", "/api/albums", "", 200, &l)
		for _, x := range l {
			if x.ID == album.ID {
				n++
			}
		}
		return n
	}
	call(me, "DELETE", "/api/albums/"+album.ID, "", 204, nil)
	if albums(me) != 0 || albums(owner) != 1 || albums(third) != 1 {
		t.Error("相册应该只从我这里没有")
	}
	sees("我删了相册", me, "", b, mine) // b 另外单独分享过
	sees("我删了相册", third, "", a, b)
	call(me, "GET", "/api/assets/"+a, "", 404, nil)
	call(me, "PATCH", "/api/albums/"+album.ID, `{"name":"y"}`, 404, nil)
	call(me, "POST", "/api/albums/"+album.ID+"/rejoin", "", 200, nil)
	sees("撤销", me, "", a, b, mine)
	call(me, "DELETE", "/api/albums/"+album.ID, "", 204, nil)
	share := func(who ...*auth.User) {
		t.Helper()
		l := []string{}
		for _, u := range who {
			l = append(l, u.ID.String())
		}
		call(owner, "PUT", "/api/albums/"+album.ID+"/privacy", `{"private":false,"members":`+ids(l...)+`}`, 200, nil)
	}
	share(me, third) // 主人存了一下，没改：我还是不要
	if albums(me) != 0 {
		t.Error("我删掉的相册又回来了")
	}
	share(third)
	call(me, "POST", "/api/albums/"+album.ID+"/rejoin", "", 404, nil)
	share(me, third)
	if albums(me) != 1 {
		t.Error("主人重新分享了，应该又有")
	}
	call(owner, "DELETE", "/api/albums/"+album.ID, "", 204, nil)
	if albums(me)+albums(owner)+albums(third) != 0 {
		t.Error("主人删了相册，大家都不该有")
	}
}

func TestDeniedSource(t *testing.T) {
	dsn := os.Getenv("WANMORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("没有测试数据库")
	}
	ctx := t.Context()
	conn, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewService(conn, nil, func(context.Context) (string, error) { return filepath.Join(root, "up"), nil }, filepath.Join(root, "thumbs"))
	may, offline := true, false
	s.SetHostAccess(func(_ context.Context, _, p string) (*HostAccess, error) {
		if offline {
			return nil, ErrHostOffline
		}
		return &HostAccess{Read: may, Path: p}, nil
	}, []Mount{{Host: root, Container: root}})
	u := &auth.User{Name: "denied-" + uuid.NewString()}
	if err := conn.QueryRowContext(ctx, `INSERT INTO users (name, password_hash) VALUES ($1, 'x') RETURNING id`, u.Name).Scan(&u.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(`DELETE FROM assets WHERE uploaded_by = $1`, u.ID)
		_, _ = conn.Exec(`DELETE FROM users WHERE id = $1`, u.ID)
	})
	src, err := s.store.AddSource(ctx, u.ID, dir, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	scan := func() {
		t.Helper()
		src, err := s.store.GetSource(ctx, u.ID, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		s.scanSources(ctx, []*Source{src})
	}
	check := func(what string, want int) {
		t.Helper()
		l, _, err := s.store.Page(ctx, Filter{User: u.ID, Uploaders: []uuid.UUID{u.ID}}, nil, 10)
		if err != nil || len(l) != want {
			t.Errorf("%s：看到 %d 张 %v，应该是 %d 张", what, len(l), err, want)
		}
	}
	scan()
	check("刚加进来", 1)
	before := time.Now()
	may = false
	s.checkAccess(ctx)
	check("取消共享", 0)
	if ids, _ := s.gone.since(before); len(ids) == 0 {
		t.Errorf("没告诉打开着的网页：%v", ids)
	}
	scan()
	check("取消共享后又扫了一次", 0)
	may = true
	s.checkAccess(ctx)
	check("重新共享", 1)
	may = false
	scan()
	check("扫描时发现取消了", 0)
	may = true
	scan()
	check("扫描时发现又共享了", 1)
	offline = true
	s.checkAccess(ctx)
	scan()
	check("盘没挂上", 1)
}
