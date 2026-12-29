-- +goose Up
-- 装在 YesNAS 里时，成员跟着 YesNAS 的账号走（见 internal/auth/hostmembers.go）。
-- away：这个人在 YesNAS 里现在不能用相册（没给权限，或者账号停用了）。他的照片都留着，只是不出现在能分享的成员里
ALTER TABLE user_sso ADD COLUMN away BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE user_sso DROP COLUMN away;
