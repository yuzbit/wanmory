package assets

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/auth"
	"github.com/wanmory/wanmory/server/internal/db"
)

// 成员打开「自动加入我的照片」：他的符合条件的照片也进共享的智能相册，大家都看得到；随时能撤，条件变了先停下
func TestJoinSmartAlbum(t *testing.T) {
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
	s := NewStore(conn)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := func() uuid.UUID {
		id := uuid.New()
		exec(`INSERT INTO users (id, name, password_hash) VALUES ($1, $2, 'x')`, id, "j"+id.String()[:12])
		t.Cleanup(func() { conn.Exec(`DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	dad, mom, gran := user(), user(), user()
	names := map[uuid.UUID]string{}
	put := func(name string, by uuid.UUID, favorite bool, rating int) uuid.UUID {
		id := uuid.New()
		names[id] = name
		exec(`INSERT INTO assets (id, original_path, type, mime_type, checksum, file_size, file_mtime, uploaded_by, favorite, rating)
			VALUES ($1, $2, 'image', 'image/jpeg', $3, 1, now(), $4, $5, $6)`, id, "/join/"+id.String(), []byte(id.String()), by, favorite, rating)
		t.Cleanup(func() { conn.Exec(`DELETE FROM assets WHERE id = $1`, id) })
		return id
	}
	put("dad", dad, true, 0)
	mom1, mom2 := put("mom1", mom, true, 0), put("mom2", mom, true, 0)
	momOther := put("mom-other", mom, false, 5)
	put("gran", gran, true, 0)
	fav := &SmartRules{Match: "all", Rules: []Rule{{Field: "photo", Op: "is", Value: "favorite"}}, TZ: "UTC"}
	album, err := s.CreateAlbum(ctx, dad, Sharing{Members: []uuid.UUID{mom, gran}}, "宝宝", nil, fav, true)
	ok(err)
	t.Cleanup(func() { conn.Exec(`DELETE FROM albums WHERE id = $1`, album) })

	// 新建时的预览：只有自己看得到的，最近的在前，张数和统计的一样
	as := auth.WithUser(ctx, &auth.User{ID: mom})
	found, err := s.Matching(as, *fav, mom, 100)
	ok(err)
	if n, err := s.CountMatching(as, *fav, mom); err != nil || n != len(found) {
		t.Errorf("预览 %d 张，统计 %d 张 %v", len(found), n, err)
	}
	for _, a := range found {
		if name := names[a.ID]; name != "" && name != "mom1" && name != "mom2" {
			t.Errorf("预览里不该有 %s", name)
		}
	}
	if one, err := s.Matching(as, *fav, mom, 1); err != nil || len(one) != 1 || one[0].ID != found[0].ID {
		t.Errorf("只要一张时应该是最近的那张 %v", err)
	}

	// 相册里（列表、张数、增量刷新、照片在哪些相册）看到的都要一样
	sees := func(when string, who uuid.UUID, want ...string) {
		t.Helper()
		as := auth.WithUser(ctx, &auth.User{ID: who})
		list, _, err := s.Page(as, Filter{User: who, Album: &album}, nil, 50)
		ok(err)
		got := []string{}
		for _, a := range list {
			got = append(got, names[a.ID])
			in, err := s.AlbumsOf(as, who, a.ID)
			ok(err)
			if !slices.Contains(in, album) {
				t.Errorf("%s：%s 的信息里没有这个相册", when, names[a.ID])
			}
			if v, err := s.VisibleIDs(as, []uuid.UUID{a.ID}, who); err != nil || len(v) != 1 {
				t.Errorf("%s：%s 打不开 %v", when, names[a.ID], err)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s：看到 %v，应该是 %v", when, got, want)
		}
		if a, err := s.Album(as, who, album); err != nil || a.Count != len(want) {
			t.Errorf("%s：张数 %+v %v，应该是 %d", when, a, err, len(want))
		}
		changed, err := s.ChangedSince(as, who, time.Time{}, &album, 50)
		ok(err)
		changed = slices.DeleteFunc(changed, func(a *Asset) bool { return a.DeletedAt != nil }) // 删掉的也返回，网页据此拿掉
		if len(changed) != len(want) {
			t.Errorf("%s：增量刷新有 %d 张，应该是 %d", when, len(changed), len(want))
		}
	}
	state := func(when string, who uuid.UUID, want string) {
		t.Helper()
		if a, err := s.Album(ctx, who, album); err != nil || a.Join != want {
			t.Errorf("%s：%+v %v，应该是 %q", when, a, err, want)
		}
	}
	all := func(when string, want ...string) {
		t.Helper()
		for _, u := range []uuid.UUID{dad, mom, gran} {
			sees(when, u, slices.Clone(want)...)
		}
	}
	all("刚建好", "dad")
	state("主人", dad, "")
	state("没打开", mom, "off")
	if n, err := s.JoinCount(ctx, mom, album); err != nil || n != 2 {
		t.Errorf("会加进去 %d 张 %v，应该是 2", n, err)
	}
	ok(s.JoinAlbum(ctx, mom, album, true))
	state("打开了", mom, "on")
	state("别人没打开", gran, "off")
	all("妈妈打开了", "dad", "mom1", "mom2")

	// 新符合条件的自动进来；收藏按传照片的人的算
	exec(`UPDATE assets SET favorite = true WHERE id = $1`, momOther)
	ok(s.SyncSmartShared(ctx))
	all("又收藏一张", "dad", "mom1", "mom2", "mom-other")
	exec(`UPDATE assets SET favorite = false WHERE id = $1`, momOther)
	ok(s.SyncSmartShared(ctx))

	// 移除自己的一张：以后不再自动进来，可以撤销
	asMom := auth.WithUser(ctx, &auth.User{ID: mom})
	ok(s.RemoveFromAlbum(asMom, album, []uuid.UUID{mom2}))
	ok(s.SyncSmartShared(ctx))
	all("移除一张", "dad", "mom1")
	ok(s.AddToAlbum(asMom, album, []uuid.UUID{mom2}))
	all("撤销", "dad", "mom1", "mom2")
	if err := s.AddToAlbum(asMom, album, []uuid.UUID{momOther}); err != ErrAlbumSynced {
		t.Errorf("不能手动加：%v", err)
	}
	asDad := auth.WithUser(ctx, &auth.User{ID: dad})
	if err := s.RemoveFromAlbum(asDad, album, []uuid.UUID{mom1}); err != ErrAlbumSynced {
		t.Errorf("主人不能替别人移除：%v", err)
	}
	// 爸爸删掉妈妈的一张：只是爸爸看不到
	yes, no := true, false
	_, err = s.UpdateMany(asDad, dad, []uuid.UUID{mom1}, Patch{Deleted: &yes})
	ok(err)
	sees("爸爸删了一张", dad, "dad", "mom2")
	sees("爸爸删了一张", gran, "dad", "mom1", "mom2")
	_, err = s.UpdateMany(asDad, dad, []uuid.UUID{mom1}, Patch{Deleted: &no})
	ok(err)

	// 主人改了条件：先停下，等她确认
	five := &SmartRules{Match: "any", Rules: append(slices.Clone(fav.Rules), Rule{Field: "rating", Op: "gt", Value: "4"}), TZ: "UTC"}
	ok(s.UpdateAlbum(ctx, album, "宝宝", five, nil))
	state("改了条件", mom, "paused")
	all("改了条件", "dad")
	ok(s.JoinAlbum(ctx, mom, album, true))
	state("确认了", mom, "on")
	all("确认了", "dad", "mom1", "mom2", "mom-other")
	zone := *five
	zone.TZ = "Asia/Shanghai"
	ok(s.UpdateAlbum(ctx, album, "宝宝成长", &zone, nil))
	state("只改名字、时区", mom, "on")

	// 从自己这里删掉相册、不再分享给她：她的照片跟着撤走
	ok(s.LeaveAlbum(ctx, mom, album, true))
	sees("妈妈不要相册了", dad, "dad")
	ok(s.LeaveAlbum(ctx, mom, album, false))
	all("撤销", "dad", "mom1", "mom2", "mom-other")
	ok(s.SetAlbumPrivacy(ctx, dad, album, Sharing{Members: []uuid.UUID{gran}}, false, false))
	sees("不分享给妈妈", dad, "dad")
	sees("不分享给妈妈", gran, "dad")
	ok(s.SetAlbumPrivacy(ctx, dad, album, Sharing{}, false, false))
	state("重新分享", mom, "off")
	all("重新分享", "dad")
	ok(s.JoinAlbum(ctx, mom, album, true))
	all("再打开", "dad", "mom1", "mom2", "mom-other")
	ok(s.JoinAlbum(ctx, mom, album, false))
	all("关掉", "dad")
	ok(s.JoinAlbum(ctx, mom, album, true))
	ok(s.SetAlbumPrivacy(ctx, dad, album, Sharing{Private: true}, false, false))
	sees("改成仅自己", dad, "dad")
	if v, err := s.VisibleIDs(ctx, []uuid.UUID{mom1}, dad); err != nil || len(v) != 0 {
		t.Errorf("改成仅自己后还看得到妈妈的 %v", err)
	}
	ok(s.JoinAlbum(ctx, dad, album, true))
	state("主人不用打开", dad, "")

	// 主人邀请：成员看到邀请，说了不用、加入过就不再出现，关掉再打开重新邀请
	invited := func(when string, who uuid.UUID, want bool) {
		t.Helper()
		if a, err := s.Album(ctx, who, album); err != nil || a.Invited != want {
			t.Errorf("%s：%+v %v，邀请应该是 %v", when, a, err, want)
		}
	}
	share := func(invite *bool, who ...uuid.UUID) {
		t.Helper()
		ok(s.SetAlbumPrivacy(ctx, dad, album, Sharing{Members: who, Invite: invite}, false, false))
	}
	share(nil, mom, gran)
	invited("没邀请", mom, false)
	share(&yes, mom, gran)
	invited("邀请了", mom, true)
	invited("主人自己", dad, false)
	ok(s.JoinAlbum(ctx, mom, album, true))
	ok(s.JoinAlbum(ctx, gran, album, false))
	invited("加入了", mom, false)
	invited("不用了", gran, false)
	answers := func(when string, momSays, granSays string) {
		t.Helper()
		if a, err := s.Album(ctx, dad, album); err != nil || !a.Invite || a.Answers[mom] != momSays || a.Answers[gran] != granSays {
			t.Errorf("%s：主人看到的 %+v %v", when, a, err)
		}
	}
	notes := func(when string, who uuid.UUID, want ...string) {
		t.Helper()
		list, err := s.InviteNotes(ctx, who)
		ok(err)
		got := []string{}
		for _, n := range list {
			got = append(got, n.Kind)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s：消息 %v，应该是 %v", when, got, want)
		}
	}
	answers("回答了", "joined", "declined")
	notes("主人", dad, "declined", "joined")
	notes("回答过的", mom)
	ok(s.UpdateAlbum(ctx, album, "宝宝", fav, nil))
	answers("改了条件", "paused", "declined")
	ok(s.JoinAlbum(ctx, mom, album, true))
	if a, err := s.Album(ctx, gran, album); err != nil || len(a.Answers) != 0 {
		t.Errorf("别人看到了谁加入 %+v %v", a, err)
	}
	share(nil, mom, gran)
	invited("只改别的", gran, false)
	ok(s.JoinAlbum(ctx, mom, album, false))
	invited("加入后又关掉", mom, false)
	answers("加入后又关掉", "stopped", "declined")
	notes("加入后又关掉", dad, "declined", "stopped")
	ok(s.LeaveAlbum(ctx, gran, album, true))
	answers("移除了相册", "stopped", "left")
	ok(s.LeaveAlbum(ctx, gran, album, false))
	share(&no, mom, gran)
	share(&yes, mom, gran)
	invited("重新邀请", mom, true)
	invited("重新邀请", gran, true)
	answers("重新邀请", "", "")
	notes("重新邀请", mom, "invited")
	notes("重新邀请", dad)
	ok(s.SetAlbumPrivacy(ctx, dad, album, Sharing{Private: true, Invite: &yes}, false, false))
	share(nil)
	invited("改过仅自己", mom, false)
	made, err := s.CreateAlbum(ctx, dad, Sharing{Invite: &yes}, "新的", nil, fav, true)
	ok(err)
	t.Cleanup(func() { conn.Exec(`DELETE FROM albums WHERE id = $1`, made) })
	if a, err := s.Album(ctx, gran, made); err != nil || !a.Invited {
		t.Errorf("创建时就邀请 %+v %v", a, err)
	}
}
