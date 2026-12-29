package assets

import (
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/db"
)

// 自动同步的智能相册分享给谁，谁就打得开里面的照片（列表、单张、图库一致）；不符合条件、不再分享了就打不开
func TestSmartAlbumSharesPhotos(t *testing.T) {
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
	user := func() uuid.UUID {
		id := uuid.New()
		exec(`INSERT INTO users (id, name, password_hash) VALUES ($1, $2, 'x')`, id, "u"+id.String()[:12])
		t.Cleanup(func() { conn.Exec(`DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	owner, member, other := user(), user(), user()
	put := func(by uuid.UUID, favorite bool) uuid.UUID {
		id := uuid.New()
		exec(`INSERT INTO assets (id, original_path, type, mime_type, checksum, file_size, file_mtime, uploaded_by, favorite)
			VALUES ($1, $2, 'image', 'image/jpeg', $3, 1, now(), $4, $5)`, id, "/smart-shared/"+id.String(), []byte(id.String()), by, favorite)
		t.Cleanup(func() { conn.Exec(`DELETE FROM assets WHERE id = $1`, id) })
		return id
	}
	fav, plain, others := put(owner, true), put(owner, false), put(other, true)
	rules := &SmartRules{Match: "all", Rules: []Rule{{Field: "photo", Op: "is", Value: "favorite"}}, TZ: "UTC"}
	if err := rules.Validate(); err != nil {
		t.Fatal(err)
	}
	album, err := s.CreateAlbum(ctx, owner, Sharing{Members: []uuid.UUID{member}}, "a", nil, rules, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Exec(`DELETE FROM albums WHERE id = $1`, album) })

	sees := func(when string, who uuid.UUID, want ...uuid.UUID) {
		t.Helper()
		got, err := s.VisibleIDs(ctx, []uuid.UUID{fav, plain, others}, who)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s：看得到 %d 张，应该是 %d 张", when, len(got), len(want))
		}
		for _, id := range want {
			if !got[id] {
				t.Fatalf("%s：看不到该看到的照片", when)
			}
		}
	}
	count := func(when string, who uuid.UUID, want int) {
		t.Helper()
		a, err := s.Album(ctx, who, album)
		if err != nil || a.Count != want {
			t.Fatalf("%s：相册 %+v %v，应该有 %d 张", when, a, err, want)
		}
	}
	sync := func() {
		t.Helper()
		if err := s.SyncSmartShared(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sees("刚建好", member, fav)
	count("刚建好", member, 1)
	sees("不是成员", other, others)

	exec(`UPDATE assets SET favorite = true WHERE id = $1`, plain)
	sync()
	sees("又收藏了一张", member, fav, plain)
	count("又收藏了一张", member, 2)
	exec(`UPDATE assets SET favorite = false WHERE id = $1`, fav)
	sync()
	sees("取消收藏", member, plain)

	if err := s.SetAlbumPrivacy(ctx, owner, album, Sharing{Members: []uuid.UUID{other}}, false, false); err != nil {
		t.Fatal(err)
	}
	sees("换了成员", member)
	sees("换了成员", other, plain, others)
	if err := s.SetAlbumPrivacy(ctx, owner, album, Sharing{Private: true}, false, false); err != nil {
		t.Fatal(err)
	}
	sees("改成仅自己", other, others)
	if err := s.SetAlbumPrivacy(ctx, owner, album, Sharing{}, false, false); err != nil {
		t.Fatal(err)
	}
	sees("所有人", member, plain)
	not := &SmartRules{Match: "all", Rules: []Rule{{Field: "photo", Op: "is_not", Value: "favorite"}}, TZ: "UTC"}
	if err := s.UpdateAlbum(ctx, album, "a", not, nil); err != nil {
		t.Fatal(err)
	}
	sees("改了条件", member, fav)
	if err := s.DeleteAlbum(ctx, album); err != nil {
		t.Fatal(err)
	}
	sees("删了相册", member)
}
