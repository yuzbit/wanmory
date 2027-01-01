package assets

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/db"
)

func TestSmartRulesValidate(t *testing.T) {
	ok := []Rule{
		{Field: "photo", Op: "is", Value: "favorite"},
		{Field: "added", Op: "in_last", Value: "30", Unit: "day"},
		{Field: "taken", Op: "in_range", Value: "2024-01-01", Value2: "2024-12-31"},
		{Field: "lens", Op: "includes", Value: "85mm"},
		{Field: "camera", Op: "empty"},
		{Field: "shutter", Op: "lt", Value: "1/125"},
		{Field: "rating", Op: "gt", Value: "3"},
		{Field: "flash", Op: "is_not", Value: "fired"},
		{Field: "album", Op: "is_not", Value: "9b1efbbd-7a24-46ca-9dea-21c0476bb750"},
		{Field: "person", Op: "all", Values: []string{"9b1efbbd-7a24-46ca-9dea-21c0476bb750", "9b1efbbd-7a24-46ca-9dea-21c0476bb751"}},
		{Field: "tag", Op: "is_not", Values: []string{"food", "pet"}},
		{Field: "place", Op: "is", Values: []string{"cn", "us|伊利诺伊州", "cz||布拉格"}},
		{Field: "text", Op: "includes", Value: "发票"},
	}
	for _, r := range ok {
		if err := (SmartRules{Match: "all", Rules: []Rule{r}, TZ: "Asia/Shanghai"}).Validate(); err != nil {
			t.Errorf("%+v 应该是对的: %v", r, err)
		}
	}
	bad := []Rule{
		{Field: "nope", Op: "is", Value: "x"},
		{Field: "photo", Op: "includes", Value: "favorite"},
		{Field: "photo", Op: "is", Value: "selfie"},
		{Field: "added", Op: "in_last", Value: "0", Unit: "day"},
		{Field: "added", Op: "in_last", Value: "3", Unit: "hour"},
		{Field: "taken", Op: "is", Value: "2024/01/01"},
		{Field: "lens", Op: "includes", Value: "  "},
		{Field: "iso", Op: "gt", Value: "abc"},
		{Field: "rating", Op: "is", Value: "6"},
		{Field: "album", Op: "is", Value: "not-an-id"},
		{Field: "person", Op: "is", Value: "小宝"},
		{Field: "person", Op: "is"},
		{Field: "tag", Op: "is", Value: "selfie"},
		{Field: "tag", Op: "all", Value: "food"},
		{Field: "place", Op: "is", Value: "|x"},
		{Field: "place", Op: "is", Value: "cn|"},
	}
	for _, r := range bad {
		if err := (SmartRules{Match: "all", Rules: []Rule{r}, TZ: "Asia/Shanghai"}).Validate(); err == nil {
			t.Errorf("%+v 应该报错", r)
		}
	}
	if (SmartRules{Match: "some", Rules: ok[:1], TZ: "UTC"}).Validate() == nil {
		t.Error("match 只能是 all 或 any")
	}
	if (SmartRules{Match: "all", Rules: ok[:1], TZ: "Mars/Base"}).Validate() == nil {
		t.Error("时区要检查")
	}
}

func TestSmartRulesSQL(t *testing.T) {
	r := SmartRules{Match: "any", TZ: "UTC", Rules: []Rule{
		{Field: "photo", Op: "is", Value: "favorite"},
		{Field: "lens", Op: "includes", Value: "50%_off"},
	}}
	var args []any
	sql := r.SQL(&args, guestID)
	if !strings.Contains(sql, " OR ") || !strings.HasPrefix(sql, "(") {
		t.Errorf("any 应该用 OR 连起来: %s", sql)
	}
	if len(args) != 1 || args[0] != `%50\%\_off%` {
		t.Errorf("百分号和下划线要转义，得到 %v", args)
	}
	// 翻译不了的条件让整个相册为空，而不是查出所有照片
	if got := (SmartRules{Match: "all", Rules: []Rule{{Field: "nope"}}}).SQL(&args, guestID); got != "false" {
		t.Errorf("得到 %s", got)
	}
}

func TestSmartRulesMultipleValues(t *testing.T) {
	var args []any
	sql := SmartRules{Match: "all", TZ: "UTC", Rules: []Rule{
		{Field: "lens", Op: "includes", Values: []string{"24mm", " ", "55mm"}},
		{Field: "camera", Op: "is_not", Values: []string{"A", "B"}},
	}}.SQL(&args, guestID)
	if len(args) != 4 || !strings.Contains(sql, " OR ") || strings.Count(sql, "<>") != 2 {
		t.Errorf("包含多个值用 OR、不是多个值用 AND，空值跳过: %s %v", sql, args)
	}
	if (SmartRules{Match: "all", TZ: "UTC", Rules: []Rule{{Field: "lens", Op: "includes", Values: []string{" "}}}}).Validate() == nil {
		t.Error("全是空值应该报错")
	}
}

func TestParseNumber(t *testing.T) {
	for in, want := range map[string]float64{"1/125": 0.008, "2.8": 2.8, " 400 ": 400, "1/4s": 0.25} {
		if got, err := parseNumber(in); err != nil || got != want {
			t.Errorf("parseNumber(%q) = %v, %v", in, got, err)
		}
	}
}

// 人物、AI 分类、地点、照片里的字真的查得对。要真的数据库，没有就跳过（见 TestMoveSource）
func TestSmartRulesAI(t *testing.T) {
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
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO geo_places (key, city, state, country, country_code) VALUES
		('80.01,1.01', '甲城', '甲省', '甲国', 'xa'), ('80.02,1.02', '乙城', '甲省', '甲国', NULL), ('80.03,1.03', '丙城', NULL, '丙国', 'xc')`)
	mom, kid := uuid.New(), uuid.New()
	exec(`INSERT INTO people (id) VALUES ($1), ($2)`, mom, kid)
	put := func(name string, lat, lon any, tag, text string, who ...uuid.UUID) {
		t.Helper()
		var id uuid.UUID
		if err := tx.QueryRowContext(ctx, `INSERT INTO assets (original_path, type, mime_type, checksum, file_size, file_mtime, latitude, longitude, tags, ocr_text)
			VALUES ($1, 'image', 'image/jpeg', $2, 1, now(), $3, $4, CASE WHEN $5 = '' THEN '{}'::text[] ELSE ARRAY[$5] END, NULLIF($6, '')) RETURNING id`,
			"/smart-ai/"+name, []byte(uuid.NewString()), lat, lon, tag, text).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, p := range who {
			exec(`INSERT INTO faces (asset_id, model_id, box_x, box_y, box_w, box_h, landmarks, score, blur, yaw, good, embedding, person_id)
				VALUES ($1, 'm', 0, 0, 1, 1, '[]', 1, 1, 0, true, array_fill(0.1, ARRAY[512])::vector, $2)`, id, p)
		}
	}
	put("a", 80.01, 1.01, "food", "", mom)
	put("b", 80.02, 1.02, "pet", "", mom, kid)
	put("c", 80.03, 1.03, "", "增值税发票", kid)
	put("d", nil, nil, "", "")
	for _, c := range []struct {
		rule Rule
		want string
	}{
		{Rule{Field: "person", Op: "is", Value: mom.String()}, "ab"},
		{Rule{Field: "person", Op: "is", Values: []string{mom.String(), kid.String()}}, "abc"},
		{Rule{Field: "person", Op: "all", Values: []string{mom.String(), kid.String()}}, "b"},
		{Rule{Field: "person", Op: "is_not", Values: []string{mom.String()}}, "cd"},
		{Rule{Field: "tag", Op: "is", Values: []string{"food", "pet"}}, "ab"},
		{Rule{Field: "tag", Op: "is_not", Values: []string{"food"}}, "bcd"},
		{Rule{Field: "place", Op: "is", Value: "甲国"}, "ab"},
		{Rule{Field: "place", Op: "is", Value: "xa"}, "a"},
		{Rule{Field: "place", Op: "is", Values: []string{"甲国|甲省|乙城", "xc||丙城"}}, "bc"},
		{Rule{Field: "place", Op: "is_not", Value: "甲国|甲省"}, "cd"},
		{Rule{Field: "text", Op: "includes", Value: "发票"}, "c"},
	} {
		rules := SmartRules{Match: "all", Rules: []Rule{c.rule}, TZ: "UTC"}
		if err := rules.Validate(); err != nil {
			t.Fatal(err)
		}
		var args []any
		rows, err := tx.QueryContext(ctx, `SELECT right(original_path, 1) FROM assets WHERE original_path LIKE '/smart-ai/%' AND `+rules.SQL(&args, guestID), args...)
		if err != nil {
			t.Fatal(c.rule, err)
		}
		var got []string
		for rows.Next() {
			var v string
			_ = rows.Scan(&v)
			got = append(got, v)
		}
		rows.Close()
		slices.Sort(got)
		if strings.Join(got, "") != c.want {
			t.Errorf("%+v 得到 %v，应该是 %s", c.rule, got, c.want)
		}
	}
}

// tag=people 只要有人的照片：脸够清楚，或者已经认出是谁；背景里模糊的路人不算
func TestTagPeople(t *testing.T) {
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
	viewer := uuid.New()
	s := &Service{db: conn, store: NewStore(conn)}
	before, err := s.countPeople(ctx, viewer)
	if err != nil {
		t.Fatal(err)
	}
	person := uuid.New()
	if _, err := conn.ExecContext(ctx, `INSERT INTO people (id) VALUES ($1)`, person); err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DELETE FROM assets WHERE original_path LIKE '/tag-people/%'`)
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DELETE FROM people WHERE id = $1`, person)
	}()
	for _, c := range []struct {
		name  string
		faces int
		good  bool
		who   *uuid.UUID
	}{{"clear", 2, true, nil}, {"known", 1, false, &person}, {"stranger", 1, false, nil}, {"empty", 0, false, nil}} {
		var id uuid.UUID
		if err := conn.QueryRowContext(ctx, `INSERT INTO assets (original_path, type, mime_type, checksum, file_size, file_mtime)
			VALUES ($1, 'image', 'image/jpeg', $2, 1, now()) RETURNING id`, "/tag-people/"+c.name, []byte(uuid.NewString())).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		for range c.faces {
			if _, err := conn.ExecContext(ctx, `INSERT INTO faces (asset_id, model_id, box_x, box_y, box_w, box_h, landmarks, score, blur, yaw, good, embedding, person_id)
				VALUES ($1, 'm', 0, 0, 1, 1, '[]', 1, 1, 0, $2, array_fill(0.1, ARRAY[512])::vector, $3)`, id, c.good, c.who); err != nil {
				t.Fatal(err)
			}
		}
	}
	after, err := s.countPeople(ctx, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if after-before != 2 {
		t.Errorf("有人的照片多了 %d 张，应该是 2", after-before)
	}
	list, _, err := s.store.Page(ctx, Filter{Order: OrderTimeline, User: viewer, Tag: tagPeople}, nil, 200)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, true, false, false} {
		if got := slices.ContainsFunc(list, func(a *Asset) bool { return a.ID == ids[i] }); got != want {
			t.Errorf("第 %d 张列出来了 %v，应该是 %v", i, got, want)
		}
	}
}
