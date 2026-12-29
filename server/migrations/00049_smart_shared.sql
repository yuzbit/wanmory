-- +goose Up
-- 共享的、自动同步的智能相册里，主人自己传的、现在符合条件的照片。能看相册的人靠它看得到这些照片
-- （缩略图、大图、图库、手机 App，见 db.Visible）。由 assets.SyncSmartShared 跟着条件更新
CREATE TABLE smart_shared (
    album_id UUID NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    asset_id UUID NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    PRIMARY KEY (album_id, asset_id)
);
CREATE INDEX smart_shared_asset_idx ON smart_shared (asset_id);

-- +goose Down
DROP TABLE smart_shared;
