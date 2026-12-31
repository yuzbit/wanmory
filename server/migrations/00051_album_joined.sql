-- +goose Up
-- 别人共享给自己的、自动同步的智能相册，成员可以打开「自动加入我的照片」：自己传的、符合条件的也进这个相册（在 smart_shared 里）。
-- 只能自己打开，因为这是把自己的照片分享出去。rules 是他打开时看过的条件：主人改了条件就先停下，等他再确认
CREATE TABLE album_joined (
    album_id  UUID NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    rules     JSONB NOT NULL,
    joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (album_id, user_id)
);

-- 成员从这样的相册里移除的自己的照片：符合条件也不再自动加进去
CREATE TABLE album_out (
    album_id UUID NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    asset_id UUID NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    PRIMARY KEY (album_id, asset_id)
);
CREATE INDEX album_out_asset_idx ON album_out (asset_id);

-- 主人邀请成员「自动加入我的照片」：成员在相册里看到一张邀请卡片，加不加入还是他自己定
ALTER TABLE albums ADD COLUMN invite BOOLEAN NOT NULL DEFAULT false, ADD COLUMN invited_at TIMESTAMPTZ;
ALTER TABLE album_members ADD COLUMN added_at TIMESTAMPTZ NOT NULL DEFAULT now();

-- 点了「不用了」，或者加入后又关掉（stopped）的成员，不再给他看邀请；主人关掉邀请再打开就重新邀请
CREATE TABLE album_declined (
    album_id UUID NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    stopped  BOOLEAN NOT NULL DEFAULT false,
    declined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (album_id, user_id)
);

-- +goose Down
DROP TABLE album_declined;
ALTER TABLE album_members DROP COLUMN added_at;
ALTER TABLE albums DROP COLUMN invite, DROP COLUMN invited_at;
DROP TABLE album_out;
DROP TABLE album_joined;
