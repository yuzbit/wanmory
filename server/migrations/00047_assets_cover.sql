-- +goose Up
-- 视频的封面是按哪一版规则做的（见 assets/cover.go）：0 是以前截第 1 秒的，后台会重新做；照片和音频用不到
ALTER TABLE assets ADD COLUMN cover_version SMALLINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE assets DROP COLUMN cover_version;
