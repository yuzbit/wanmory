package db

import "strings"

// shared 是「照片 a 分享给了 u，或者本来就是他的」
const shared = `(NOT EXISTS (SELECT 1 FROM sources vsrc WHERE vsrc.id = A.source_id AND (NOT vsrc.enabled OR vsrc.denied))
		AND (A.uploaded_by IS NULL OR A.uploaded_by = $U
		OR EXISTS (SELECT 1 FROM asset_shares vs WHERE vs.asset_id = A.id AND vs.user_id = $U)
		OR EXISTS (SELECT 1 FROM library_shares vl WHERE vl.owner_id = A.uploaded_by AND vl.user_id = $U)
		OR EXISTS (SELECT 1 FROM album_assets vx JOIN albums val ON val.id = vx.album_id
			WHERE vx.asset_id = A.id AND NOT val.private
			  AND (val.owner_id = A.uploaded_by OR vx.added_by = A.uploaded_by)
			  AND (val.owner_id = $U
			       OR NOT EXISTS (SELECT 1 FROM album_members vm WHERE vm.album_id = val.id)
			       OR EXISTS (SELECT 1 FROM album_members vm WHERE vm.album_id = val.id AND vm.user_id = $U))
			  AND NOT EXISTS (SELECT 1 FROM album_left vf WHERE vf.album_id = val.id AND vf.user_id = $U))
		OR EXISTS (SELECT 1 FROM smart_shared vs JOIN albums val ON val.id = vs.album_id
			WHERE vs.asset_id = A.id AND NOT val.private AND val.kind = 'smart' AND val.auto_sync
			  AND (val.owner_id = A.uploaded_by OR EXISTS (SELECT 1 FROM album_joined vj WHERE vj.album_id = val.id AND vj.user_id = A.uploaded_by))
			  AND (val.owner_id = $U OR NOT EXISTS (SELECT 1 FROM album_members vm WHERE vm.album_id = val.id)
			       OR EXISTS (SELECT 1 FROM album_members vm WHERE vm.album_id = val.id AND vm.user_id = $U))
			  AND NOT EXISTS (SELECT 1 FROM album_left vf WHERE vf.album_id = val.id AND vf.user_id = $U))))`

func fill(sql, a, u string) string { return strings.NewReplacer("A.", a+".", "$U", u).Replace(sql) }

// Visible 是「照片 a 看的人 u 看得到」的 SQL 条件（a 是 assets 表的别名，u 是 SQL 参数，例如 $2）。
// 照片默认只有上传的人看得到，别人看得到的情况：
//   - 没有上传人（建账号以前传的老数据）：全家都看得到。新导入的照片一律有主人
//   - 上传的人把这张分享给了他（asset_shares），或者把自己传的全部分享给了他（library_shares）
//   - 照片在一个共享相册里，是上传的人自己放进去的（或者相册主人就是上传的人），而看的人能看这个相册
//     （全家的共享相册，或者他是主人、成员；自己把相册删掉了的不算）。别人分享给自己的照片放进相册不算，不会转分享出去。
//     自动同步的智能相册没有 album_assets，符合条件的照片在 smart_shared 里：主人的，和打开了「自动加入我的照片」的成员的（见 assets.SyncSmartShared）
//
// 别人的照片自己删掉了的（asset_marks.removed_at）不算看得到，别人不受影响。
// 停用的来源、主人已经不能读的来源里的照片谁都看不到（文件不动，重新启用、权限回来就恢复）。
//
// 管理员也一样：只看得到自己的和别人分享的，看不到别人的内容（管理员管统计、账号、AI 服务，不看照片）。
// 访客（没登录）用 uuid.Nil，只看得到全家都能看的。隐藏、主人删除的另外判断。
func Visible(a, u string) string {
	return fill(`(`+shared+` AND (A.uploaded_by IS NOT DISTINCT FROM $U
		OR NOT EXISTS (SELECT 1 FROM asset_marks vk WHERE vk.asset_id = A.id AND vk.user_id = $U AND vk.removed_at IS NOT NULL)))`, a, u)
}

// Reachable 是「u 能按 ID 打开照片 a」：看得到的，加上他自己删掉、还在他的「最近删除」里的
func Reachable(a, u string) string {
	return fill(`(`+shared+` AND (A.uploaded_by IS NOT DISTINCT FROM $U
		OR NOT EXISTS (SELECT 1 FROM asset_marks vk WHERE vk.asset_id = A.id AND vk.user_id = $U AND vk.gone)))`, a, u)
}

// 收藏、星级这些记号是各人自己的：主人的在 assets 上，别人的在 asset_marks 里。
// 下面几个是「在 u 看来」的值，a、u 同 Visible；访客看到的是主人的

const guest = `'00000000-0000-0000-0000-000000000000'::uuid`

func mark(own, others, a, u string) string {
	return fill(`(CASE WHEN A.uploaded_by = $U OR $U = `+guest+` THEN `+own+` ELSE `+others+` END)`, a, u)
}

const marks = ` FROM asset_marks mk WHERE mk.asset_id = A.id AND mk.user_id = $U`

func Favorite(a, u string) string {
	return mark(`A.favorite`, `EXISTS (SELECT 1`+marks+` AND mk.favorite)`, a, u)
}

func FavoritedAt(a, u string) string {
	return mark(`A.favorited_at`, `(SELECT mk.favorited_at`+marks+`)`, a, u)
}

func Rating(a, u string) string {
	return mark(`A.rating`, `COALESCE((SELECT mk.rating`+marks+`), 0)`, a, u)
}

func BurstReviewed(a, u string) string {
	return mark(`A.burst_reviewed`, `EXISTS (SELECT 1`+marks+` AND mk.burst_reviewed)`, a, u)
}

func NoHighlight(a, u string) string {
	return mark(`A.no_highlight`, `EXISTS (SELECT 1`+marks+` AND mk.no_highlight)`, a, u)
}

// DeletedAt：别人的照片是自己删掉它的时间；主人删掉的见 Hidden
func DeletedAt(a, u string) string {
	return mark(`A.deleted_at`, `COALESCE((SELECT mk.removed_at`+marks+`), CASE WHEN A.uploaded_by IS NULL THEN A.deleted_at END)`, a, u)
}

// Hidden：主人删掉的照片，对别人来说和主人隐藏了一样，哪里都没有
func Hidden(a, u string) string {
	return mark(`A.hidden`, `(A.hidden OR (A.deleted_at IS NOT NULL AND A.uploaded_by IS NOT NULL))`, a, u)
}

// Trashed 是「在 u 的『最近删除』里」：自己删掉的，不管是自己传的还是别人的
func Trashed(a, u string) string {
	return fill(`(CASE WHEN A.uploaded_by IS NULL OR A.uploaded_by = $U THEN A.deleted_at IS NOT NULL OR EXISTS (SELECT 1`+marks+` AND mk.removed_at IS NOT NULL)
		ELSE A.deleted_at IS NULL AND NOT A.hidden AND EXISTS (SELECT 1`+marks+` AND mk.removed_at IS NOT NULL) END)`, a, u)
}
