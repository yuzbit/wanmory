package assets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/wanmory/wanmory/server/internal/ai"
	"github.com/wanmory/wanmory/server/internal/auth"
	"github.com/wanmory/wanmory/server/internal/db"
	"github.com/wanmory/wanmory/server/internal/geo"
	"github.com/wanmory/wanmory/server/internal/httpx"
)

var (
	ErrAlbumNotFound = errors.New("相册不存在")
	ErrAlbumSynced   = errors.New("这个智能相册按条件自动同步，不能手动添加或移除照片")
	ErrNotShareable  = errors.New("别人分享给你的照片不能放进共享相册，只能放进私有相册")
	ErrAlbumNotOwner = errors.New("只有建这个相册的人能改它")
)

// albumVisible 是「user（参数 $n）看得到相册 al」的条件：自己建的；或者共享的，而且没限定成员（全家都能看）或限定的成员里有他，他也没有把它从自己这里删掉
func albumVisible(u string) string {
	return `(al.owner_id = ` + u + ` OR (NOT al.private AND (
		NOT EXISTS (SELECT 1 FROM album_members m WHERE m.album_id = al.id) OR
		EXISTS (SELECT 1 FROM album_members m WHERE m.album_id = al.id AND m.user_id = ` + u + `))
		AND NOT EXISTS (SELECT 1 FROM album_left f WHERE f.album_id = al.id AND f.user_id = ` + u + `)))`
}

const maxAlbumName = 100 // 相册名最多多少个字

// Album 是一个相册。Count 和 Cover 只算没隐藏、没删除的照片（自己的私有相册还算上自己隐藏的），和相册里看到的一致。
// 智能相册（Kind 是 smart）带着条件 Rules；AutoSync 为 true 时照片按条件现查，不存在 album_assets 里。
// Private 的只有主人（Owner）看得到；HideMine 是主人自己传的照片同时隐藏，见 migrations/00023_albums_private.sql
type Album struct {
	Owner     *uuid.UUID  `json:"owner"`
	OwnerName string      `json:"owner_name"`
	Private   bool        `json:"private"`
	HideMine  bool        `json:"hide_mine"`
	Members   []uuid.UUID `json:"members"` // 共享相册只给这几个人看（不含主人）；空的是全家都能看
	ID        uuid.UUID   `json:"id"`
	Name      string      `json:"name"`
	Kind      string      `json:"kind"` // normal 或 smart
	Rules     *SmartRules `json:"rules"`
	AutoSync  bool        `json:"auto_sync"`
	Count     int         `json:"count"`
	Cover     *uuid.UUID  `json:"cover"`                // 封面：用户选的那张；没选（或选的不在了）时是相册里最新一张有缩略图的照片，都没有时为空
	CoverBlur string      `json:"cover_blur,omitempty"` // 封面的占位小图，见 blur.go
	CoverSet  bool        `json:"cover_set"`            // 封面是用户选的（网页上可以「恢复默认封面」）
	// Join 是我的照片自动加入这个相册没有：off、on，paused 是主人改了条件、等我确认；不能加入的相册是空的，见 JoinAlbum
	Join    string `json:"join,omitempty"`
	Invited bool   `json:"invited,omitempty"` // 主人邀请我自动加入照片，我还没回答
	Invite  bool   `json:"invite"`            // 主人在邀请成员自动加入照片
	// Answers 是成员对「自动加入我的照片」的回答，只有主人看得到：joined 正在加入，paused 主人改了条件、等他确认，
	// declined 不用了，stopped 加入后又关掉，left 把相册从自己这里移除了；没回答的不在里面
	Answers   map[uuid.UUID]string `json:"answers,omitempty"`
	CreatedAt time.Time            `json:"created_at"`
}

// synced 是按条件现查的智能相册
func (a *Album) synced() bool { return a.Kind == "smart" && a.AutoSync && a.Rules != nil }

// rulesBy 是条件里的收藏、星级按谁的算（SQL 表达式）：相册主人
func rulesBy(owner *uuid.UUID) string {
	if owner == nil {
		return guestID
	}
	return `'` + owner.String() + `'::uuid`
}

// smartIn 是「照片在这个自动同步的智能相册里」的条件，viewer 是看的人。私有相册按条件现查。
// 共享相册里是 smart_shared 的照片（主人的，和打开了「自动加入我的照片」的成员的），全家共用的现查；
// 主人自己看时还有别人另外分享给他的、符合条件的。成员没打开开关时，看不到自己的照片在里面，和别人看到的一样
func smartIn(args *[]any, rules *SmartRules, album uuid.UUID, of albumAccess, viewer uuid.UUID) string {
	match := rules.SQL(args, rulesBy(of.Owner))
	if of.Private {
		return match
	}
	*args = append(*args, album)
	n := len(*args)
	if of.owned(viewer) {
		match += fmt.Sprintf(` AND NOT EXISTS (SELECT 1 FROM album_out xo WHERE xo.album_id = $%d AND xo.asset_id = assets.id)`, n)
	} else {
		match += ` AND uploaded_by IS NULL`
	}
	return fmt.Sprintf(`((%s) OR id IN (SELECT asset_id FROM smart_shared WHERE album_id = $%d))`, match, n)
}

// joined 是「成员 j（album_joined）的照片现在自动加入相册 al」：他确认过的就是现在的条件（时区不算），也还看得到这个相册
var joined = `(j.rules - 'tz') = (al.rules - 'tz') AND NOT al.private AND ` + albumVisible(`j.user_id`)

// albumCondition 是「在某个相册里」的条件，照片列表按相册筛选时用
const albumCondition = `id IN (SELECT asset_id FROM album_assets WHERE album_id = $%d)`

// Albums 是 user 看得到的相册：共享的，加上他自己的私有相册
func (s *Store) Albums(ctx context.Context, user uuid.UUID) ([]Album, error) {
	return s.queryAlbums(ctx, user, ``)
}

// Album 是一个相册；user 看不到（别人的私有相册）时和不存在一样
func (s *Store) Album(ctx context.Context, user, id uuid.UUID) (*Album, error) {
	list, err := s.queryAlbums(ctx, user, `al.id = $1`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrAlbumNotFound
	}
	return &list[0], nil
}

// queryAlbums 查 user 看得到的相册，cond 是另外的条件（可以为空），参数从 $1 起
func (s *Store) queryAlbums(ctx context.Context, user uuid.UUID, cond string, args ...any) ([]Album, error) {
	args = append(args, user)
	u := fmt.Sprintf(`$%d`, len(args))
	where := ` WHERE ` + albumVisible(u)
	if cond != "" {
		where += ` AND ` + cond
	}
	visible := `a.deleted_at IS NULL AND (NOT a.hidden OR (al.private AND al.owner_id = ` + u + ` AND a.hidden_by = ` + u + `))
		AND ` + db.Visible("a", u)
	rows, err := s.db.QueryContext(ctx, `
		SELECT al.id, al.name, al.kind, al.rules, al.auto_sync, al.created_at,
		       al.owner_id, COALESCE((SELECT name FROM users WHERE id = al.owner_id), ''), al.private, al.hide_mine,
		       (SELECT COALESCE(string_agg(user_id::text, ','), '') FROM album_members WHERE album_id = al.id),
		       (SELECT a.id FROM assets a WHERE a.id = al.cover_id AND `+visible+` AND a.thumbnail_path IS NOT NULL),
		       (SELECT count(*) FROM album_assets x JOIN assets a ON a.id = x.asset_id
		        WHERE x.album_id = al.id AND `+visible+`),
		       (SELECT a.id FROM album_assets x JOIN assets a ON a.id = x.asset_id
		        WHERE x.album_id = al.id AND `+visible+` AND a.thumbnail_path IS NOT NULL
		        ORDER BY `+takenExpr+` DESC, a.id DESC LIMIT 1),
		       CASE WHEN al.private OR al.kind <> 'smart' OR NOT al.auto_sync OR al.rules IS NULL OR al.owner_id IS NULL
		                 OR al.owner_id = `+u+` OR `+u+` = `+guestID+` THEN ''
		            ELSE COALESCE((SELECT CASE WHEN `+joined+` THEN 'on' ELSE 'paused' END
		                           FROM album_joined j WHERE j.album_id = al.id AND j.user_id = `+u+`), 'off') END,
		       al.invite AND NOT EXISTS (SELECT 1 FROM album_declined d WHERE d.album_id = al.id AND d.user_id = `+u+`),
		       al.invite,
		       (SELECT COALESCE(string_agg(x.user_id::text || ':' || x.answer, ','), '') FROM (
		          SELECT f.user_id, 'left' AS answer FROM album_left f WHERE f.album_id = al.id
		          UNION ALL SELECT j.user_id, CASE WHEN `+joined+` THEN 'joined' ELSE 'paused' END FROM album_joined j
		          WHERE j.album_id = al.id AND `+albumVisible(`j.user_id`)+`
		          UNION ALL SELECT d.user_id, CASE WHEN d.stopped THEN 'stopped' ELSE 'declined' END FROM album_declined d
		          WHERE d.album_id = al.id AND `+albumVisible(`d.user_id`)+`) x
		        WHERE al.owner_id = `+u+` AND al.auto_sync)
		FROM albums al`+where+`
		ORDER BY al.created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Album{}
	for rows.Next() {
		var a Album
		var rules []byte
		var chosen *uuid.UUID
		var members, answers string
		if err := rows.Scan(&a.ID, &a.Name, &a.Kind, &rules, &a.AutoSync, &a.CreatedAt,
			&a.Owner, &a.OwnerName, &a.Private, &a.HideMine, &members, &chosen, &a.Count, &a.Cover, &a.Join, &a.Invited, &a.Invite, &answers); err != nil {
			return nil, err
		}
		a.Members, a.Answers = uuidList(members), map[uuid.UUID]string{}
		for _, x := range strings.Split(answers, ",") {
			who, answer, _ := strings.Cut(x, ":")
			if id, err := uuid.Parse(who); err == nil {
				a.Answers[id] = answer
			}
		}
		a.Invited = a.Invited && a.Join == "off"
		if chosen != nil {
			a.Cover, a.CoverSet = chosen, true
		}
		if rules != nil {
			if err := json.Unmarshal(rules, &a.Rules); err != nil {
				return nil, fmt.Errorf("相册 %s 的条件格式不对: %w", a.ID, err)
			}
		}
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 自动同步的智能相册没有 album_assets，数量和封面按条件现查
	for i := range list {
		if a := &list[i]; a.synced() {
			if err := s.smartStats(ctx, a, user); err != nil {
				return nil, err
			}
		}
	}
	return list, s.coverBlurs(ctx, list)
}

// uuidList 拆开 string_agg 拼起来的 ID
func uuidList(s string) []uuid.UUID {
	ids := []uuid.UUID{}
	for _, m := range strings.Split(s, ",") {
		if id, err := uuid.Parse(m); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Store) smartStats(ctx context.Context, a *Album, user uuid.UUID) error {
	args := []any{}
	scope := scopeConditions[ScopeNormal]
	if a.Private && a.Owner != nil && *a.Owner == user { // 自己的私有相册：自己隐藏的也算
		args = append(args, user)
		scope = `deleted_at IS NULL AND (NOT hidden OR hidden_by = $1)`
	}
	args = append(args, user)
	visible := db.Visible("assets", fmt.Sprintf("$%d", len(args)))
	where := ` WHERE ` + scope + ` AND ` + visible + ` AND ` + smartIn(&args, a.Rules, a.ID, albumAccess{Owner: a.Owner, Private: a.Private}, user)
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM assets`+where, args...).Scan(&a.Count); err != nil {
		return err
	}
	if a.CoverSet {
		return nil // 用户选了封面
	}
	err := s.db.QueryRowContext(ctx, `SELECT id FROM assets`+where+` AND thumbnail_path IS NOT NULL
		ORDER BY `+takenExpr+` DESC, id DESC LIMIT 1`, args...).Scan(&a.Cover)
	if errors.Is(err, sql.ErrNoRows) {
		a.Cover = nil
		return nil
	}
	return err
}

// CountMatching 是有多少张照片符合条件，新建智能相册时实时显示「N 项符合」
// （只数 user 看得到的）
func (s *Store) CountMatching(ctx context.Context, rules SmartRules, user uuid.UUID) (int, error) {
	args := []any{user}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM assets WHERE `+scopeConditions[ScopeNormal]+
		` AND `+db.Visible("assets", "$1")+` AND `+rules.SQL(&args, "$1"), args...).Scan(&n)
	return n, err
}

// Matching 是符合条件的照片里最近的 limit 张，新建智能相册时「预览匹配结果」用，和 CountMatching 数的是同一批
func (s *Store) Matching(ctx context.Context, rules SmartRules, user uuid.UUID, limit int) ([]*Asset, error) {
	args := []any{user, limit}
	return s.query(ctx, `SELECT `+assetColumns(ctx)+` FROM assets WHERE `+scopeConditions[ScopeNormal]+
		` AND `+db.Visible("assets", "$1")+` AND `+rules.SQL(&args, "$1")+` ORDER BY `+takenExpr+` DESC, id DESC LIMIT $2`, args...)
}

// addable 是照片 a 能不能由 who 放进相册 al（a、al 是表别名，who 是 SQL 表达式）：私有相册里放自己看得到的；
// 共享相册里只放自己传的和全家共用的——放进共享相册就分享给了能看相册的人，别人分享给自己的不能这样转出去
func addable(a, al, who string) string {
	return `(CASE WHEN ` + al + `.private THEN ` + db.Visible(a, who) +
		` ELSE (` + a + `.uploaded_by IS NULL OR ` + a + `.uploaded_by = ` + who + `) END)`
}

// snapshot 把现在符合条件的照片放进相册（不自动同步的智能相册建好、改了条件时用），原来的先清掉。
// 只放主人能放的（见 addable）
func snapshot(ctx context.Context, tx *sql.Tx, album uuid.UUID, rules SmartRules) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM album_assets WHERE album_id = $1`, album); err != nil {
		return err
	}
	args := []any{album}
	_, err := tx.ExecContext(ctx, `INSERT INTO album_assets (album_id, asset_id)
		SELECT $1, assets.id FROM assets JOIN albums al ON al.id = $1
		WHERE `+scopeConditions[ScopeNormal]+` AND `+addable("assets", "al", "al.owner_id")+` AND `+rules.SQL(&args, "al.owner_id"), args...)
	return err
}

// CreateAlbum 新建相册，owner 是建的人。普通相册同时放进 assets 里的照片（可以为空）；
// 智能相册（rules 不为空）不自动同步时，把现在符合条件的照片放进去。
func (s *Store) CreateAlbum(ctx context.Context, owner uuid.UUID, share Sharing, name string, assets []uuid.UUID, rules *SmartRules, autoSync bool) (uuid.UUID, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	kind, rulesJSON, err := albumKind(rules)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err = tx.QueryRowContext(ctx, `INSERT INTO albums (name, kind, rules, auto_sync, owner_id, private)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		name, kind, rulesJSON, rules != nil && autoSync, nullUUID(owner), share.Private).Scan(&id)
	if err != nil {
		return uuid.Nil, err
	}
	if err := setMembers(ctx, tx, id, owner, share); err != nil {
		return uuid.Nil, err
	}
	if rules != nil && !autoSync {
		err = snapshot(ctx, tx, id, *rules)
	} else if rules == nil {
		err = addToAlbum(ctx, tx, id, owner, assets)
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := syncSmartShared(ctx, tx, id); err != nil {
		return uuid.Nil, err
	}
	return id, tx.Commit()
}

func albumKind(rules *SmartRules) (kind string, rulesJSON []byte, err error) {
	if rules == nil {
		return "normal", nil, nil
	}
	rulesJSON, err = json.Marshal(rules)
	return "smart", rulesJSON, err
}

// UpdateAlbum 改相册名；智能相册还可以改条件和是否自动同步（rules 为空时不改条件）。
// 改成不自动同步时，把现在符合条件的照片放进去；改成自动同步时，清掉存下的照片，以后按条件现查。
func (s *Store) UpdateAlbum(ctx context.Context, id uuid.UUID, name string, rules *SmartRules, autoSync *bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := expectRow(tx.ExecContext(ctx, `UPDATE albums SET name = $2, updated_at = now() WHERE id = $1`, id, name)); err != nil {
		return err
	}
	if rules != nil || autoSync != nil {
		var kind string
		var current []byte
		var sync bool
		if err := tx.QueryRowContext(ctx, `SELECT kind, rules, auto_sync FROM albums WHERE id = $1`, id).
			Scan(&kind, &current, &sync); err != nil {
			return err
		}
		if kind != "smart" {
			return errors.New("只有智能相册有条件")
		}
		if rules == nil {
			rules = &SmartRules{}
			if err := json.Unmarshal(current, rules); err != nil {
				return err
			}
		}
		if autoSync != nil {
			sync = *autoSync
		}
		rulesJSON, err := json.Marshal(rules)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE albums SET rules = $2, auto_sync = $3 WHERE id = $1`, id, rulesJSON, sync); err != nil {
			return err
		}
		if sync {
			_, err = tx.ExecContext(ctx, `DELETE FROM album_assets WHERE album_id = $1`, id)
		} else {
			err = snapshot(ctx, tx, id, *rules)
		}
		if err != nil {
			return err
		}
		if err := syncSmartShared(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// albumRules 返回自动同步的智能相册的条件；普通相册、不自动同步的返回 nil
func (s *Store) albumRules(ctx context.Context, id uuid.UUID) (*SmartRules, error) {
	var kind string
	var rules []byte
	var sync bool
	err := s.db.QueryRowContext(ctx, `SELECT kind, rules, auto_sync FROM albums WHERE id = $1`, id).Scan(&kind, &rules, &sync)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAlbumNotFound
	}
	if err != nil || kind != "smart" || !sync || rules == nil {
		return nil, err
	}
	var r SmartRules
	if err := json.Unmarshal(rules, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// resolve 把筛选条件里要先查一下的部分查好：搜索词先找出搜到的照片，智能相册换成它的条件
func (s *Store) resolve(ctx context.Context, f *Filter) error {
	if f.Query != "" && f.matches == nil {
		if s.searcher == nil {
			return ErrSearchUnavailable
		}
		ids, err := s.searcher(ctx, f.Query)
		if errors.Is(err, ai.ErrUnavailable) {
			if strings.Contains(err.Error(), "还没下载") { // AI 服务说模型没下载（ml/wanmory_ml/app.py 的 503）
				return ErrSearchNeedsModels
			}
			return fmt.Errorf("%w（%v）", ErrSearchUnavailable, err)
		}
		if err != nil {
			return err
		}
		f.matches = append([]uuid.UUID{}, ids...) // 没搜到时是空的（不是 nil），不会再搜一次
	}
	return s.resolveAlbum(ctx, f)
}

// resolveAlbum：按相册筛选时，自动同步的智能相册改成按条件筛选
func (s *Store) resolveAlbum(ctx context.Context, f *Filter) error {
	if f.Album == nil {
		return nil
	}
	acc, err := s.albumAccess(ctx, *f.Album)
	if errors.Is(err, ErrAlbumNotFound) {
		return nil // 相册不存在：照常按 album_assets 筛，结果是空的
	}
	if err != nil {
		return err
	}
	if !acc.canSee(f.User) {
		f.blocked = true
		return nil
	}
	f.ownPrivate = acc.Private
	rules, err := s.albumRules(ctx, *f.Album)
	f.smart, f.smartOf = rules, acc
	return err
}

// albumAccess 是相册的主人和是否私有，判断谁能看、谁能改
type albumAccess struct {
	Owner    *uuid.UUID
	Private  bool
	HideMine bool
	Members  string // 共享相册限定的成员，逗号隔开；空的是全家
	Left     string // 谁把它从自己这里删掉了，逗号隔开
}

func (s *Store) albumAccess(ctx context.Context, id uuid.UUID) (albumAccess, error) {
	var a albumAccess
	err := s.db.QueryRowContext(ctx, `SELECT owner_id, private, hide_mine,
		(SELECT COALESCE(string_agg(user_id::text, ','), '') FROM album_members WHERE album_id = $1),
		(SELECT COALESCE(string_agg(user_id::text, ','), '') FROM album_left WHERE album_id = $1)
		FROM albums WHERE id = $1`, id).Scan(&a.Owner, &a.Private, &a.HideMine, &a.Members, &a.Left)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrAlbumNotFound
	}
	return a, err
}

// Sharing 是相册给谁看：Private 只有主人；不然 Members 里的人（空的是全家，以后新加的成员也算）
type Sharing struct {
	Private bool        `json:"private"`
	Members []uuid.UUID `json:"members"`
	Invite  *bool       `json:"invite"` // 邀请他们自动加入照片（见 JoinAlbum），没带就不变
}

// setMembers 换掉共享相册限定的成员（主人自己不用列）；私有相册清空
func setMembers(ctx context.Context, tx *sql.Tx, album, owner uuid.UUID, share Sharing) error {
	invite := share.Invite
	if share.Private {
		invite = new(bool)
	}
	if invite != nil {
		// 重新打开邀请：以前说过不用的也再邀请一次
		if _, err := tx.ExecContext(ctx, `DELETE FROM album_declined WHERE album_id = $1 AND $2 AND EXISTS (SELECT 1 FROM albums WHERE id = $1 AND NOT invite)`, album, *invite); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE albums SET invite = $2, invited_at = CASE WHEN $2 AND NOT invite THEN now() ELSE invited_at END WHERE id = $1`, album, *invite); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM album_members WHERE album_id = $1 AND ($2 OR NOT user_id = ANY($3::uuid[]))`,
		album, share.Private, uuidStrings(share.Members)); err != nil {
		return err
	}
	if !share.Private && len(share.Members) == 0 {
		return nil
	}
	// 不再分享给他了：以后重新分享时，他以前从自己这里删掉过、说过不用自动加入都不算了；
	// 他的照片也不再自动加入，要他自己再打开
	for _, table := range []string{"album_left", "album_declined", "album_joined"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE album_id = $1 AND ($2 OR NOT user_id = ANY($3::uuid[]))`,
			album, share.Private, uuidStrings(share.Members)); err != nil {
			return err
		}
	}
	if share.Private {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO album_members (album_id, user_id)
		SELECT $1, id FROM users WHERE id = ANY($2::uuid[]) AND id <> $3 ON CONFLICT DO NOTHING`, album, uuidStrings(share.Members), owner)
	return err
}

func (a albumAccess) owned(user uuid.UUID) bool { return a.Owner != nil && *a.Owner == user }

// canSee：共享相册全家（或限定的那几个人）都能看，也能往里放照片、换封面；私有相册只有主人。和 albumVisible 一致
func (a albumAccess) canSee(user uuid.UUID) bool {
	if a.owned(user) {
		return true
	}
	return !a.Private && !slices.Contains(strings.Split(a.Left, ","), user.String()) && (a.Members == "" || slices.Contains(strings.Split(a.Members, ","), user.String()))
}

// canManage：改名、删除、改私有只有主人；共享相册主人不在了（或是管理员）时管理员也行
func (a albumAccess) canManage(user uuid.UUID, admin bool) bool {
	return a.owned(user) || (!a.Private && admin)
}

// CheckAlbum 检查 user 能不能看（manage 为 true 时：能不能改）这个相册。看不到的和不存在一样，返回 ErrAlbumNotFound
func (s *Store) CheckAlbum(ctx context.Context, user uuid.UUID, admin bool, id uuid.UUID, manage bool) error {
	acc, err := s.albumAccess(ctx, id)
	if err != nil {
		return err
	}
	if !acc.canSee(user) {
		return ErrAlbumNotFound
	}
	if manage && !acc.canManage(user, admin) {
		return ErrAlbumNotOwner
	}
	return nil
}

// PrivacyPreview 是改私有之前给用户看的数：相册里自己传的、别人传的（隐藏不了）、自己传的里面也在共享相册里的，
// 以及现在因为这个相册隐藏着的（改回共享时问要不要取消隐藏）
type PrivacyPreview struct {
	Mine     int `json:"mine"`
	Others   int `json:"others"`
	InShared int `json:"in_shared"`
	Hidden   int `json:"hidden"`
}

func (s *Store) AlbumPrivacyPreview(ctx context.Context, user, id uuid.UUID) (PrivacyPreview, error) {
	var p PrivacyPreview
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE a.uploaded_by = $2 AND NOT a.hidden),
		       count(*) FILTER (WHERE a.uploaded_by IS DISTINCT FROM $2 AND NOT a.hidden),
		       count(*) FILTER (WHERE a.uploaded_by = $2 AND NOT a.hidden AND EXISTS (
		           SELECT 1 FROM album_assets y JOIN albums o ON o.id = y.album_id
		           WHERE y.asset_id = a.id AND o.id <> $1 AND NOT o.private)),
		       count(*) FILTER (WHERE a.hidden_via = $1 AND a.hidden_by = $2)
		FROM album_assets x JOIN assets a ON a.id = x.asset_id
		WHERE x.album_id = $1 AND a.deleted_at IS NULL`, id, user).Scan(&p.Mine, &p.Others, &p.InShared, &p.Hidden)
	return p, err
}

// SetAlbumPrivacy 改相册私有 / 共享（共享时给哪些人看）。hideMine 只在私有时有效：打开时把相册里 user 自己传的照片隐藏（记下是这个相册隐藏的；
// 自动同步的智能相册见 SyncSmartHidden）；
// 关掉（或改回共享）时 unhide 为 true 就取消这些照片的隐藏，否则照片还隐藏着，只是不再记是这个相册
func (s *Store) SetAlbumPrivacy(ctx context.Context, user, id uuid.UUID, share Sharing, hideMine, unhide bool) error {
	private := share.Private
	hideMine = hideMine && private
	rules, err := s.albumRules(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := expectRow(tx.ExecContext(ctx, `UPDATE albums SET private = $2, hide_mine = $3, updated_at = now() WHERE id = $1`,
		id, private, hideMine)); err != nil {
		return err
	}
	var owner uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(owner_id, $2) FROM albums WHERE id = $1`, id, user).Scan(&owner); err != nil {
		return err
	}
	if err := setMembers(ctx, tx, id, owner, share); err != nil {
		return err
	}
	if hideMine {
		_, err = tx.ExecContext(ctx, `
			UPDATE assets SET hidden = true, hidden_by = $2, hidden_via = $1, updated_at = now()
			WHERE id IN (SELECT asset_id FROM album_assets WHERE album_id = $1)
			  AND uploaded_by = $2 AND NOT hidden AND deleted_at IS NULL`, id, user)
	} else if unhide {
		_, err = tx.ExecContext(ctx, `
			UPDATE assets SET hidden = false, hidden_by = NULL, hidden_via = NULL, updated_at = now()
			WHERE hidden_via = $1 AND hidden_by = $2`, id, user)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE assets SET hidden_via = NULL WHERE hidden_via = $1`, id)
	}
	if err != nil {
		return err
	}
	if err := syncSmartShared(ctx, tx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if hideMine && rules != nil { // 自动同步的智能相册不存 album_assets，按条件现查着隐藏
		return s.SyncSmartHidden(ctx)
	}
	return nil
}

// DeleteAlbum 删除相册，里面的照片不动
func (s *Store) DeleteAlbum(ctx context.Context, id uuid.UUID) error {
	return expectRow(s.db.ExecContext(ctx, `DELETE FROM albums WHERE id = $1`, id))
}

// AddToAlbum 把照片放进相册，已经在里面的跳过。自动同步的智能相册不能手动加，只能把自己移除过的加回来（见 RemoveFromAlbum）
func (s *Store) AddToAlbum(ctx context.Context, album uuid.UUID, assets []uuid.UUID) error {
	if n, err := s.putBack(ctx, album, assets); err != nil || n > 0 {
		return err
	}
	if err := s.checkManual(ctx, album); err != nil {
		return err
	}
	// 共享相册里放了别人分享给自己的照片：不放，告诉用户
	var refused int
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM assets a JOIN albums al ON al.id = $1
		WHERE a.id = ANY($2::uuid[]) AND NOT `+addable("a", "al", "$3"), album, uuidStrings(assets), auth.UserID(ctx)).
		Scan(&refused); err != nil {
		return err
	}
	if refused > 0 {
		return ErrNotShareable
	}
	if err := addToAlbum(ctx, s.db, album, auth.UserID(ctx), assets); err != nil {
		return err
	}
	// 私有相册开着「同时隐藏」：新放进来的主人自己传的照片也隐藏
	_, err := s.db.ExecContext(ctx, `
		UPDATE assets SET hidden = true, hidden_by = al.owner_id, hidden_via = al.id, updated_at = now()
		FROM albums al
		WHERE al.id = $1 AND al.private AND al.hide_mine AND assets.id = ANY($2::uuid[])
		  AND assets.uploaded_by = al.owner_id AND NOT assets.hidden AND assets.deleted_at IS NULL`, album, uuidStrings(assets))
	return err
}

func (s *Store) checkManual(ctx context.Context, album uuid.UUID) error {
	rules, err := s.albumRules(ctx, album)
	if err != nil {
		return err
	}
	if rules != nil {
		return ErrAlbumSynced
	}
	return nil
}

// LeaveAlbum 把别人的共享相册从 user 这里删掉（left 为 false 时加回来）：他看不到这个相册，也看不到只在里面分享给他的照片，
// 相册和别人不受影响
func (s *Store) LeaveAlbum(ctx context.Context, user, album uuid.UUID, left bool) error {
	query := `DELETE FROM album_left WHERE album_id = $1 AND user_id = $2`
	if left {
		query = `INSERT INTO album_left (album_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`
	}
	return s.changeShared(ctx, album, query, album, user)
}

// changeShared 执行一条改动，同时让相册里自动加入的照片跟上（见 syncSmartShared）
func (s *Store) changeShared(ctx context.Context, album uuid.UUID, query string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if err := syncSmartShared(ctx, tx, album); err != nil {
		return err
	}
	return tx.Commit()
}

// JoinAlbum 打开、关掉「自动加入我的照片」：user 自己传的、符合条件的照片自动进这个别人共享的智能相册，看得到相册的人都看得到。
// 照片还是他的，关掉就都撤出来，也算回答了主人的邀请（不用了）。主人改了条件时先停下（Album.Join 是 paused），再打开一次就是确认了新的条件
func (s *Store) JoinAlbum(ctx context.Context, user, album uuid.UUID, on bool) error {
	if !on {
		return s.changeShared(ctx, album, `WITH was AS (DELETE FROM album_joined WHERE album_id = $1 AND user_id = $2 RETURNING 1)
			INSERT INTO album_declined (album_id, user_id, stopped) VALUES ($1, $2, EXISTS (SELECT 1 FROM was)) ON CONFLICT DO NOTHING`, album, user)
	}
	return s.changeShared(ctx, album, `WITH no AS (DELETE FROM album_declined WHERE album_id = $1 AND user_id = $2)
		INSERT INTO album_joined (album_id, user_id, rules)
		SELECT id, $2, rules FROM albums WHERE id = $1 AND NOT private AND kind = 'smart' AND auto_sync AND rules IS NOT NULL AND owner_id <> $2
		ON CONFLICT (album_id, user_id) DO UPDATE SET rules = EXCLUDED.rules, joined_at = now()`, album, user)
}

// InviteNote 是一条和「自动加入我的照片」有关的消息，手机 app 的消息列表和通知用：
// Kind 是 invited（Name 邀请了我，我还没回答），或者我的相册里成员的回答 joined、declined、stopped
type InviteNote struct {
	Kind      string    `json:"kind"`
	Album     uuid.UUID `json:"album"`
	AlbumName string    `json:"album_name"`
	Name      string    `json:"name"`
	At        time.Time `json:"at"`
}

// InviteNotes 是最近一个月 user 该知道的邀请和回答，新的在前
func (s *Store) InviteNotes(ctx context.Context, user uuid.UUID) ([]InviteNote, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.kind, n.id, n.album, COALESCE(w.name, ''), n.at FROM (
		    SELECT 'invited' AS kind, al.id, al.name AS album, al.owner_id AS who,
		           GREATEST(al.invited_at, (SELECT added_at FROM album_members m WHERE m.album_id = al.id AND m.user_id = $1)) AS at
		    FROM albums al WHERE al.invite AND al.kind = 'smart' AND al.auto_sync AND al.owner_id <> $1 AND `+albumVisible(`$1`)+`
		      AND NOT EXISTS (SELECT 1 FROM album_joined j WHERE j.album_id = al.id AND j.user_id = $1)
		      AND NOT EXISTS (SELECT 1 FROM album_declined d WHERE d.album_id = al.id AND d.user_id = $1)
		    UNION ALL
		    SELECT 'joined', al.id, al.name, j.user_id, j.joined_at FROM album_joined j JOIN albums al ON al.id = j.album_id
		    WHERE al.owner_id = $1 AND `+joined+`
		    UNION ALL
		    SELECT CASE WHEN d.stopped THEN 'stopped' ELSE 'declined' END, al.id, al.name, d.user_id, d.declined_at
		    FROM album_declined d JOIN albums al ON al.id = d.album_id WHERE al.owner_id = $1 AND NOT al.private
		) n LEFT JOIN users w ON w.id = n.who
		WHERE n.at > now() - interval '30 days' ORDER BY n.at DESC LIMIT 50`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []InviteNote{}
	for rows.Next() {
		var n InviteNote
		if err := rows.Scan(&n.Kind, &n.Album, &n.AlbumName, &n.Name, &n.At); err != nil {
			return nil, err
		}
		list = append(list, n)
	}
	return list, rows.Err()
}

// JoinCount 是打开「自动加入我的照片」时会进这个相册的照片有几张
func (s *Store) JoinCount(ctx context.Context, user, album uuid.UUID) (n int, err error) {
	rules, err := s.albumRules(ctx, album)
	if err != nil || rules == nil {
		return 0, err
	}
	args := []any{album, user}
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM assets WHERE uploaded_by = $2 AND `+joinable(*rules, &args), args...).Scan(&n)
	return n, err
}

// joinable 是照片能不能自动进共享的智能相册 $1：符合条件（收藏、星级按传照片的人的算），也没被传的人移除过
func joinable(rules SmartRules, args *[]any) string {
	return scopeConditions[ScopeNormal] + ` AND ` + rules.SQL(args, "assets.uploaded_by") + `
		AND NOT EXISTS (SELECT 1 FROM album_out xo WHERE xo.album_id = $1 AND xo.asset_id = assets.id)`
}

// takeBack 是成员从自动同步的智能相册里移除照片：自己的以后不再自动加进去，别人的只从他自己这里删掉。主人不能移，要改条件
func (s *Store) takeBack(ctx context.Context, user, album uuid.UUID, assets []uuid.UUID) error {
	acc, err := s.albumAccess(ctx, album)
	if err != nil {
		return err
	}
	if acc.owned(user) {
		return ErrAlbumSynced
	}
	mine, theirs, err := s.splitMine(ctx, user, assets)
	if err != nil {
		return err
	}
	if len(theirs) > 0 {
		yes := true
		if _, err := s.UpdateMany(ctx, user, theirs, Patch{Deleted: &yes}); err != nil {
			return err
		}
	}
	return s.changeShared(ctx, album, `INSERT INTO album_out (album_id, asset_id)
		SELECT album_id, asset_id FROM smart_shared WHERE album_id = $1 AND asset_id = ANY($2::uuid[]) ON CONFLICT DO NOTHING`, album, uuidStrings(mine))
}

// putBack 撤销 takeBack 里自己的那些，返回几张
func (s *Store) putBack(ctx context.Context, album uuid.UUID, assets []uuid.UUID) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM album_out o USING assets a
		WHERE o.album_id = $1 AND o.asset_id = ANY($2::uuid[]) AND a.id = o.asset_id AND a.uploaded_by = $3`,
		album, uuidStrings(assets), auth.UserID(ctx))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	return n, s.syncShared(ctx, album)
}

// RemoveFromAlbum 把照片移出相册。相册主人什么都能移；别人只能移自己传的、自己放的，
// 其他人的照片只从他自己这里删掉（见 UpdateMany），相册里还有，别人照样看得到
func (s *Store) RemoveFromAlbum(ctx context.Context, album uuid.UUID, assets []uuid.UUID) error {
	user := auth.UserID(ctx)
	if err := s.checkManual(ctx, album); errors.Is(err, ErrAlbumSynced) {
		return s.takeBack(ctx, user, album, assets)
	} else if err != nil {
		return err
	}
	acc, err := s.albumAccess(ctx, album)
	if err != nil {
		return err
	}
	if !acc.owned(user) {
		var theirs []uuid.UUID
		if assets, theirs, err = s.splitAlbum(ctx, user, album, assets); err != nil {
			return err
		}
		if len(theirs) > 0 {
			yes := true
			if _, err := s.UpdateMany(ctx, user, theirs, Patch{Deleted: &yes}); err != nil {
				return err
			}
		}
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM album_assets WHERE album_id = $1 AND asset_id = ANY($2::uuid[])`, album, uuidStrings(assets)); err != nil {
		return err
	}
	// 因为这个相册隐藏的照片，移出相册就回到图库
	_, err = s.db.ExecContext(ctx, `
		UPDATE assets SET hidden = false, hidden_by = NULL, hidden_via = NULL, updated_at = now()
		WHERE hidden_via = $1 AND id = ANY($2::uuid[])`, album, uuidStrings(assets))
	return err
}

// splitAlbum 把相册里的照片分成 user 能移出去的（自己传的、自己放的）和别人的
func (s *Store) splitAlbum(ctx context.Context, user, album uuid.UUID, ids []uuid.UUID) (mine, theirs []uuid.UUID, err error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.id, COALESCE(a.uploaded_by = $3 OR x.added_by = $3, false)
		FROM album_assets x JOIN assets a ON a.id = x.asset_id
		WHERE x.album_id = $1 AND a.id = ANY($2::uuid[])`, album, uuidStrings(ids), user)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var own bool
		if err := rows.Scan(&id, &own); err != nil {
			return nil, nil, err
		}
		if own {
			mine = append(mine, id)
		} else {
			theirs = append(theirs, id)
		}
	}
	return mine, theirs, rows.Err()
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// addToAlbum 把 who 能放的照片（见 addable）放进相册
func addToAlbum(ctx context.Context, db execer, album, who uuid.UUID, assets []uuid.UUID) error {
	if len(assets) == 0 {
		return nil
	}
	// 只放还存在的照片；相册不存在时外键报错，交给调用方。
	// 新放进去的照片顺便更新 updated_at，打开着这个相册的网页增量刷新时就能拿到它们
	_, err := db.ExecContext(ctx, `
		WITH added AS (
			INSERT INTO album_assets (album_id, asset_id, added_by)
			SELECT $1, a.id, NULLIF($3::uuid, '00000000-0000-0000-0000-000000000000'::uuid) FROM assets a JOIN albums al ON al.id = $1
			WHERE a.id = ANY($2::uuid[]) AND `+addable("a", "al", "$3")+`
			ON CONFLICT DO NOTHING
			RETURNING asset_id
		)
		UPDATE assets SET updated_at = now() WHERE id IN (SELECT asset_id FROM added)`, album, uuidStrings(assets), who)
	if isForeignKeyViolation(err) {
		return ErrAlbumNotFound
	}
	return err
}

func expectRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAlbumNotFound
	}
	return nil
}

func isForeignKeyViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 23503")
}

// ---- 接口 ----

// listAlbums：GET /api/albums，从新到旧
func (s *Service) listAlbums(w http.ResponseWriter, r *http.Request) {
	s.freshen(r.Context())
	list, err := s.store.Albums(r.Context(), auth.UserID(r.Context()))
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, list)
}

// createAlbum：POST /api/albums，请求体 {"name": "旅行", "asset_ids": [...]}（asset_ids 可以不带），返回新相册
func (s *Service) createAlbum(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string      `json:"name"`
		AssetIDs []uuid.UUID `json:"asset_ids"`
		Rules    *SmartRules `json:"rules"` // 有条件就是智能相册
		AutoSync bool        `json:"auto_sync"`
		Private  *bool       `json:"private"`   // 不带时默认共享（给所有人）
		Members  []uuid.UUID `json:"members"`   // 共享时只给这几个人看；空的是全家
		HideMine bool        `json:"hide_mine"` // 私有时同时隐藏相册里我传的照片，见 SetAlbumPrivacy
		Invite   *bool       `json:"invite"`    // 邀请成员自动加入照片，见 Sharing
	}
	if !decode(w, r, &req) {
		return
	}
	name, ok := albumName(w, req.Name)
	if !ok || !validRules(w, req.Rules) {
		return
	}
	share := Sharing{Private: req.Private != nil && *req.Private, Members: req.Members, Invite: req.Invite}
	if len(req.AssetIDs) > maxBatch {
		httpx.Error(w, http.StatusBadRequest, "一次放进相册的照片太多了")
		return
	}
	user := auth.UserID(r.Context())
	id, err := s.store.CreateAlbum(r.Context(), user, share, name, req.AssetIDs, req.Rules, req.AutoSync)
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	if req.HideMine && share.Private {
		if err := s.store.SetAlbumPrivacy(r.Context(), user, id, share, true, false); err != nil {
			httpx.InternalError(w, err)
			return
		}
	}
	s.respondAlbum(w, r, id, http.StatusCreated)
}

// updateAlbum：PATCH /api/albums/{id}，请求体 {"name": "新名字"}；智能相册还可以带 rules、auto_sync
func (s *Service) updateAlbum(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	var req struct {
		Name     string      `json:"name"`
		Rules    *SmartRules `json:"rules"`
		AutoSync *bool       `json:"auto_sync"`
	}
	if !decode(w, r, &req) {
		return
	}
	name, ok := albumName(w, req.Name)
	if !ok || !validRules(w, req.Rules) || !s.allowed(w, r, id, true) {
		return
	}
	if !albumResult(w, s.store.UpdateAlbum(r.Context(), id, name, req.Rules, req.AutoSync)) {
		return
	}
	s.respondAlbum(w, r, id, http.StatusOK)
}

// setAlbumCover：PUT /api/albums/{id}/cover，请求体 {"asset_id": "..."} 选一张照片当封面，{"asset_id": null} 恢复默认
func (s *Service) setAlbumCover(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	var req struct {
		AssetID *uuid.UUID `json:"asset_id"`
	}
	if !decode(w, r, &req) || !s.allowed(w, r, id, false) {
		return
	}
	err := s.store.SetAlbumCover(r.Context(), id, req.AssetID)
	if errors.Is(err, ErrNotFound) {
		httpx.Error(w, http.StatusBadRequest, "选的照片不存在")
		return
	}
	if !albumResult(w, err) {
		return
	}
	s.respondAlbum(w, r, id, http.StatusOK)
}

// SetAlbumCover 设置相册封面，asset 为 nil 时恢复默认（最新一张）
func (s *Store) SetAlbumCover(ctx context.Context, id uuid.UUID, asset *uuid.UUID) error {
	err := expectRow(s.db.ExecContext(ctx, `UPDATE albums SET cover_id = $2, updated_at = now() WHERE id = $1`, id, asset))
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	return err
}

// deleteAlbum：DELETE /api/albums/{id}，照片不删。别人的共享相册只是从自己这里删掉（见 LeaveAlbum）
func (s *Service) deleteAlbum(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok || !s.allowed(w, r, id, false) {
		return
	}
	user := auth.UserID(r.Context())
	err := s.store.CheckAlbum(r.Context(), user, false, id, true)
	if errors.Is(err, ErrAlbumNotOwner) {
		err = s.store.LeaveAlbum(r.Context(), user, id, true)
	} else if err == nil {
		err = s.store.DeleteAlbum(r.Context(), id)
	}
	if albumResult(w, err) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// rejoinAlbum：POST /api/albums/{id}/rejoin，撤销把别人的共享相册从自己这里删掉。返回相册；已经不再分享给自己的回答 404
func (s *Service) rejoinAlbum(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	if !albumResult(w, s.store.LeaveAlbum(r.Context(), auth.UserID(r.Context()), id, false)) || !s.allowed(w, r, id, false) {
		return
	}
	s.respondAlbum(w, r, id, http.StatusOK)
}

// inviteNotes：GET /api/albums/invites，见 InviteNotes
func (s *Service) inviteNotes(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.InviteNotes(r.Context(), auth.UserID(r.Context()))
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, list)
}

// previewJoin：GET /api/albums/{id}/join，打开「自动加入我的照片」会加进去几张；joinAlbum：PUT，请求体 {"on": true}，返回相册
func (s *Service) previewJoin(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok || !s.allowed(w, r, id, false) {
		return
	}
	n, err := s.store.JoinCount(r.Context(), auth.UserID(r.Context()), id)
	if albumResult(w, err) {
		httpx.JSON(w, http.StatusOK, map[string]int{"count": n})
	}
}

func (s *Service) joinAlbum(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if !decode(w, r, &req) || !s.allowed(w, r, id, false) {
		return
	}
	if albumResult(w, s.store.JoinAlbum(r.Context(), auth.UserID(r.Context()), id, req.On)) {
		s.respondAlbum(w, r, id, http.StatusOK)
	}
}

// addAlbumAssets：POST /api/albums/{id}/assets，请求体 {"ids": [...]}；removeAlbumAssets：POST .../assets/remove
func (s *Service) addAlbumAssets(w http.ResponseWriter, r *http.Request) {
	s.changeAlbumAssets(w, r, s.store.AddToAlbum)
}

func (s *Service) removeAlbumAssets(w http.ResponseWriter, r *http.Request) {
	s.changeAlbumAssets(w, r, s.store.RemoveFromAlbum)
}

func (s *Service) changeAlbumAssets(w http.ResponseWriter, r *http.Request,
	change func(ctx context.Context, album uuid.UUID, assets []uuid.UUID) error) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	var req struct {
		IDs []uuid.UUID `json:"ids"`
	}
	if !decode(w, r, &req) || !s.allowed(w, r, id, false) {
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > maxBatch {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("一次要选 1 到 %d 张", maxBatch))
		return
	}
	if !albumResult(w, change(r.Context(), id, req.IDs)) {
		return
	}
	s.respondAlbum(w, r, id, http.StatusOK)
}

// allowed 检查现在登录的人能不能看（manage：能不能改）这个相册，不能时回答 404 / 403
func (s *Service) allowed(w http.ResponseWriter, r *http.Request, id uuid.UUID, manage bool) bool {
	u := auth.UserFrom(r.Context())
	if u == nil {
		httpx.Error(w, http.StatusUnauthorized, "请先登录")
		return false
	}
	return albumResult(w, s.store.CheckAlbum(r.Context(), u.ID, false, id, manage))
}

// albumPrivacy：GET /api/albums/{id}/privacy，改私有之前要显示的数（见 PrivacyPreview）
func (s *Service) albumPrivacy(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok || !s.allowed(w, r, id, true) {
		return
	}
	p, err := s.store.AlbumPrivacyPreview(r.Context(), auth.UserID(r.Context()), id)
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, p)
}

// setAlbumPrivacy：PUT /api/albums/{id}/privacy，请求体 {"private": false, "members": [...], "hide_mine": false, "unhide": true}，
// members 是共享给哪些人（空的是全家），hide_mine、unhide 见 SetAlbumPrivacy。返回改好的相册
func (s *Service) setAlbumPrivacy(w http.ResponseWriter, r *http.Request) {
	id, ok := albumID(w, r)
	if !ok {
		return
	}
	var req struct {
		Sharing
		HideMine bool `json:"hide_mine"`
		Unhide   bool `json:"unhide"`
	}
	if !decode(w, r, &req) || !s.allowed(w, r, id, true) {
		return
	}
	err := s.store.SetAlbumPrivacy(r.Context(), auth.UserID(r.Context()), id, req.Sharing, req.HideMine, req.Unhide)
	if !albumResult(w, err) {
		return
	}
	s.respondAlbum(w, r, id, http.StatusOK)
}

func (s *Service) respondAlbum(w http.ResponseWriter, r *http.Request, id uuid.UUID, status int) {
	a, err := s.store.Album(r.Context(), auth.UserID(r.Context()), id)
	if !albumResult(w, err) {
		return
	}
	httpx.JSON(w, status, a)
}

// albumResult 把相册不存在变成 404，其他错误变成 500；没有错误时返回 true
func albumResult(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrAlbumNotFound):
		httpx.Error(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrAlbumSynced):
		httpx.Error(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrAlbumNotOwner), errors.Is(err, ErrNotShareable):
		httpx.Error(w, http.StatusForbidden, err.Error())
	default:
		httpx.InternalError(w, err)
	}
	return false
}

func albumID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "相册 ID 格式不对")
		return id, false
	}
	return id, true
}

func albumName(w http.ResponseWriter, raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	if name == "" || utf8.RuneCountInString(name) > maxAlbumName {
		httpx.Error(w, http.StatusBadRequest, "相册名要有 1 到 100 个字")
		return "", false
	}
	return name, true
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(dst); err != nil {
		httpx.Error(w, http.StatusBadRequest, "请求格式不对")
		return false
	}
	return true
}

func validRules(w http.ResponseWriter, rules *SmartRules) bool {
	if rules == nil {
		return true
	}
	if err := rules.Validate(); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// previewSmart：POST /api/albums/preview，请求体是条件，返回 {"count": 符合条件的照片数}；
// 带 ?items=60 时还有 "items"：最近的 60 张（最多 100 张）
func (s *Service) previewSmart(w http.ResponseWriter, r *http.Request) {
	var rules SmartRules
	if !decode(w, r, &rules) || !validRules(w, &rules) {
		return
	}
	n, err := s.store.CountMatching(r.Context(), rules, auth.UserID(r.Context()))
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	resp := map[string]any{"count": n}
	if want, _ := strconv.Atoi(r.URL.Query().Get("items")); want > 0 {
		list, err := s.store.Matching(r.Context(), rules, auth.UserID(r.Context()), min(want, 100))
		if err != nil {
			httpx.InternalError(w, err)
			return
		}
		if list == nil {
			list = []*Asset{}
		}
		resp["items"] = list
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// valueFields 是可以列出已有值的字段（条件里填相机型号、镜头时下拉提示）
var valueFields = map[string]bool{"camera": true, "make": true, "lens": true}

// fieldValues：GET /api/albums/values?field=camera|make|lens，返回照片里出现过的值，按字母排
func (s *Service) fieldValues(w http.ResponseWriter, r *http.Request) {
	field := r.URL.Query().Get("field")
	if !valueFields[field] {
		httpx.Error(w, http.StatusBadRequest, "field 应该是 camera、make 或 lens")
		return
	}
	expr := smartFields[field].expr
	rows, err := s.db.QueryContext(r.Context(), `SELECT DISTINCT `+expr+` AS v FROM assets
		WHERE `+scopeConditions[ScopeNormal]+` AND `+db.Visible("assets", "$1")+` AND `+expr+` <> '' ORDER BY v LIMIT 500`,
		auth.UserID(r.Context()))
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			httpx.InternalError(w, err)
			return
		}
		list = append(list, v)
	}
	httpx.JSON(w, http.StatusOK, list)
}

// placeValues：GET /api/albums/places，看得到的照片都在哪些城市拍的，照片多的在前。智能相册选「地点」时用
func (s *Service) placeValues(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT g.city, max(g.city_en), COALESCE(g.state, ''), max(g.state_en), COALESCE(g.country, ''), max(g.country_code), sum(a.n)
		FROM (SELECT `+geo.KeyExpr+` AS key, count(*) AS n FROM assets
		      WHERE latitude IS NOT NULL AND longitude IS NOT NULL AND `+scopeConditions[ScopeNormal]+` AND `+db.Visible("assets", "$1")+`
		      GROUP BY 1) a
		JOIN geo_places g ON g.key = a.key AND g.city <> '' AND COALESCE(g.country_code, g.country, '') <> ''
		GROUP BY g.city, COALESCE(g.state, ''), COALESCE(g.country, ''), COALESCE(g.country_code, '') ORDER BY 7 DESC, 1 LIMIT 2000`,
		auth.UserID(r.Context()))
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	defer rows.Close()
	type place struct {
		City        string  `json:"city"`
		CityEn      *string `json:"city_en"`
		State       string  `json:"state"`
		StateEn     *string `json:"state_en"`
		Country     string  `json:"country"`
		CountryCode *string `json:"country_code"`
		Count       int     `json:"count"`
	}
	list := []place{}
	for rows.Next() {
		var p place
		if err := rows.Scan(&p.City, &p.CityEn, &p.State, &p.StateEn, &p.Country, &p.CountryCode, &p.Count); err != nil {
			httpx.InternalError(w, err)
			return
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, list)
}

// nullUUID 把 uuid.Nil（没登录、没有人）存成 NULL
func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// SyncSmartHidden 让开着「同时隐藏」的私有、自动同步的智能相册跟上条件：主人自己传的、现在符合条件的照片隐藏（记下是这个相册隐藏的）；
// 因为它隐藏、现在不符合条件了的（例如取消了收藏）取消隐藏。这种相册的照片随时会因为新上传、读完元数据、改收藏星级而变，
// 所以除了改设置时，RunHiddenSync 还定时做，改收藏星级、批量修改后也马上做一次
func (s *Store) SyncSmartHidden(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, owner_id, rules FROM albums
		WHERE private AND hide_mine AND kind = 'smart' AND auto_sync AND rules IS NOT NULL AND owner_id IS NOT NULL`)
	if err != nil {
		return err
	}
	type target struct {
		id, owner uuid.UUID
		rules     SmartRules
	}
	var list []target
	for rows.Next() {
		var t target
		var raw []byte
		if err := rows.Scan(&t.id, &t.owner, &raw); err != nil {
			rows.Close()
			return err
		}
		if json.Unmarshal(raw, &t.rules) == nil {
			list = append(list, t)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range list {
		args := []any{t.id, t.owner}
		cond := `COALESCE((` + t.rules.SQL(&args, "$2") + `), false)`
		if _, err := s.db.ExecContext(ctx, `
			UPDATE assets SET hidden = true, hidden_by = $2, hidden_via = $1, updated_at = now()
			WHERE deleted_at IS NULL AND NOT hidden AND uploaded_by = $2 AND `+cond, args...); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `
			UPDATE assets SET hidden = false, hidden_by = NULL, hidden_via = NULL, updated_at = now()
			WHERE hidden_via = $1 AND hidden_by = $2 AND NOT `+cond, args...); err != nil {
			return err
		}
	}
	return nil
}

// syncSmartShared 让 smart_shared 里这个相册的照片和条件一致：共享的、自动同步的智能相册是主人自己传的、
// 和打开了「自动加入我的照片」的成员传的（见 JoinAlbum），现在符合条件的照片，
// 别的相册没有。能看相册的人靠它看得到这些照片（见 db.Visible）
func syncSmartShared(ctx context.Context, tx *sql.Tx, album uuid.UUID) error {
	var owner *uuid.UUID
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT owner_id, rules FROM albums
		WHERE id = $1 AND NOT private AND kind = 'smart' AND auto_sync AND rules IS NOT NULL AND owner_id IS NOT NULL`, album).Scan(&owner, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `DELETE FROM smart_shared WHERE album_id = $1`, album)
		return err
	}
	if err != nil {
		return err
	}
	var rules SmartRules
	if err := json.Unmarshal(raw, &rules); err != nil {
		return err
	}
	args := []any{album, *owner}
	_, err = tx.ExecContext(ctx, `
		WITH want AS MATERIALIZED (SELECT id FROM assets
		     WHERE uploaded_by IN (SELECT $2::uuid UNION SELECT j.user_id FROM album_joined j JOIN albums al ON al.id = j.album_id WHERE al.id = $1 AND `+joined+`)
		       AND `+joinable(rules, &args)+`),
		     gone AS (DELETE FROM smart_shared WHERE album_id = $1 AND asset_id NOT IN (SELECT id FROM want))
		INSERT INTO smart_shared (album_id, asset_id)
		SELECT $1, id FROM want WHERE id NOT IN (SELECT asset_id FROM smart_shared WHERE album_id = $1)
		ON CONFLICT DO NOTHING`, args...)
	return err
}

// SyncSmartShared 把所有共享的、自动同步的智能相册同步一遍：照片随时会因为新上传、认出人脸、改收藏星级而符合或不再符合条件
func (s *Store) SyncSmartShared(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM albums WHERE NOT private AND kind = 'smart' AND auto_sync`)
	if err != nil {
		return err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var failed error
	for _, id := range ids { // 一个相册出错不耽误别的
		if err := s.syncShared(ctx, id); err != nil {
			failed = fmt.Errorf("album %s: %w", id, err)
		}
	}
	return failed
}

func (s *Store) syncShared(ctx context.Context, album uuid.UUID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := syncSmartShared(ctx, tx, album); err != nil {
		return err
	}
	return tx.Commit()
}

// RunHiddenSync 在后台定时做 SyncSmartHidden 和 SyncSmartShared，直到 ctx 结束；KickHiddenSync 让它马上做一次
func (s *Service) RunHiddenSync(ctx context.Context) {
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		if err := s.store.SyncSmartHidden(ctx); err != nil && ctx.Err() == nil {
			log.Printf("assets: syncing hidden photos in smart albums failed: %v", err)
		}
		if err := s.store.SyncSmartShared(ctx); err != nil && ctx.Err() == nil {
			log.Printf("assets: syncing shared photos in smart albums failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.hiddenKick:
		}
	}
}

// KickHiddenSync 让 RunHiddenSync 马上同步一次（已经排着一次了就不重复）
func (s *Service) KickHiddenSync() {
	select {
	case s.hiddenKick <- struct{}{}:
	default:
	}
}
