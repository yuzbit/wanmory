-- +goose Up
-- 别人传的照片（分享给自己的、全家共用的）上，各人自己的记号：收藏、星级、删除、连拍整理过、不放进精选。
-- 自己传的照片这些还在 assets 上，那是主人的；谁也改不到别人的（规则见 internal/db/visible.go）
CREATE TABLE asset_marks (
    asset_id       UUID NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    favorite       BOOLEAN NOT NULL DEFAULT false,
    favorited_at   TIMESTAMPTZ,
    rating         SMALLINT NOT NULL DEFAULT 0,
    removed_at     TIMESTAMPTZ,                    -- 他删除的时间：只是他看不到，在他自己的「最近删除」里
    gone           BOOLEAN NOT NULL DEFAULT false, -- 他在「最近删除」里又永久删除了：对他来说不再有这张
    burst_reviewed BOOLEAN NOT NULL DEFAULT false,
    no_highlight   BOOLEAN NOT NULL DEFAULT false,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, asset_id)
);
CREATE INDEX asset_marks_asset_idx ON asset_marks (asset_id);
CREATE INDEX asset_marks_updated_idx ON asset_marks (user_id, updated_at);

-- 没有主人的老照片是全家共用的，以前的收藏、星级也是共用的：每人留一份，以后各改各的
INSERT INTO asset_marks (asset_id, user_id, favorite, favorited_at, rating, burst_reviewed, no_highlight)
SELECT a.id, u.id, a.favorite, a.favorited_at, a.rating, a.burst_reviewed, a.no_highlight
FROM assets a CROSS JOIN users u
WHERE a.uploaded_by IS NULL AND (a.favorite OR a.rating > 0 OR a.burst_reviewed OR a.no_highlight);

-- 谁把共享相册从自己这里删掉了：只是他看不到，相册和里面的照片不动
CREATE TABLE album_left (
    album_id UUID NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    left_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (album_id, user_id)
);

-- 主人不能再读这个来源的文件夹了（YesNAS 里取消了共享）：里面的照片先不给看，权限回来就恢复
ALTER TABLE sources ADD COLUMN denied BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE sources DROP COLUMN denied;
DROP TABLE album_left;
DROP TABLE asset_marks;
