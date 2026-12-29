package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// 装在 YesNAS 里时，成员跟着 YesNAS 的账号走，不用每个人先打开一次相册：
//   - YesNAS 里能用相册的人，这里没有的就建一个（和第一次单点登录进来时一样），改名、管理员身份跟着改
//   - 不能用了的（没给权限、账号停用）记成 away：照片都留着，不再出现在能分享的成员里，登录作废
//   - 账号删掉了的，成员也删掉：从 NAS 文件夹导入的照片只去掉相册里的记录，文件不动
//
// 只管和 YesNAS 账号绑定着的成员；用万象自己的密码登录的、同名但没绑定的都不动

const (
	hostSyncEvery = time.Minute
	hostSyncFresh = 2 * time.Second // 刚同步过的，看成员列表时不再问
	hostSyncWait  = 3 * time.Second // 看成员列表时最多等这么久
	maxHostName   = 24              // YesNAS 的用户名最长 24 个字
)

// hostPerson 是 YesNAS 的一个账号。ID 就是单点登录里的 sub
type hostPerson struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Admin bool   `json:"admin"`
	May   bool   `json:"may"` // 现在能用相册
}

// hostPeople 是全部账号。Last 是 YesNAS 给过的最大编号：编号不超过它、又不在 Users 里的，是删掉了的人。
// 比它大的不认识（例如 YesNAS 重装过、恢复了旧的备份），这种不能当作删掉了
type hostPeople struct {
	Users []hostPerson `json:"users"`
	Last  int64        `json:"last"`
}

func (p hostPeople) deleted(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n < 1 || n > p.Last || len(p.Users) == 0 {
		return false
	}
	for _, u := range p.Users {
		if u.ID == id {
			return false
		}
	}
	return true
}

type hostSync struct {
	base, token string
	turn        chan struct{} // 同时只有一个在同步
	last        time.Time     // 上次同步完的时间，拿着 turn 才能读写
	client      *http.Client
	leave       func(ctx context.Context, user uuid.UUID) error
}

// SetHostMembers 接上 YesNAS：成员跟着它的账号走。leave 在删掉一个成员之前调用，去掉他从 NAS 文件夹导入的照片记录
func (s *Service) SetHostMembers(base, token string, leave func(ctx context.Context, user uuid.UUID) error) {
	s.host = &hostSync{base: strings.TrimRight(base, "/"), token: token, turn: make(chan struct{}, 1),
		client: &http.Client{Timeout: 10 * time.Second}, leave: leave}
}

// RunHostMembers 每分钟同步一次，直到 ctx 结束
func (s *Service) RunHostMembers(ctx context.Context) {
	if s.host == nil {
		return
	}
	said := ""
	for {
		err := s.syncHost(ctx)
		if msg := fmt.Sprint(err); err != nil && msg != said && ctx.Err() == nil {
			log.Printf("auth: cannot read the members from YesNAS: %v", err)
			said = msg // 一直连不上时只记一次
		} else if err == nil {
			said = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(hostSyncEvery):
		}
	}
}

// freshHost 让成员列表是现在的：马上同步一次，太久就不等了（在后台接着做）
func (s *Service) freshHost(ctx context.Context) {
	if s.host == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.syncHost(context.WithoutCancel(ctx))
	}()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(hostSyncWait):
	}
}

func (s *Service) syncHost(ctx context.Context) error {
	h := s.host
	select {
	case h.turn <- struct{}{}:
		defer func() { <-h.turn }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if time.Since(h.last) < hostSyncFresh {
		return nil
	}
	c, err := s.loadSSO(ctx)
	if err != nil || !c.enabled() || !c.Host {
		return err // 单点登录不是 YesNAS 给的：编号对不上，不管
	}
	people, ok, err := h.ask(ctx)
	if err != nil || !ok {
		return err
	}
	if err := s.applyHost(ctx, c.Issuer, people); err != nil {
		return err
	}
	h.last = time.Now()
	return nil
}

// ask 向 YesNAS 要全部账号。ok 是 false 时是旧版 YesNAS，还没有这个接口
func (h *hostSync) ask(ctx context.Context) (people hostPeople, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.base+"/api/v1/webapps/photos/members", bytes.NewReader([]byte("{}")))
	if err != nil {
		return people, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Import-Token", h.token)
	resp, err := h.client.Do(req)
	if err != nil {
		return people, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUnauthorized: // 旧版对不认识的地址要登录
		return people, false, nil
	default:
		return people, false, fmt.Errorf("YesNAS returned %d", resp.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&people)
	return people, err == nil, err
}

func (s *Service) applyHost(ctx context.Context, issuer string, people hostPeople) error {
	type member struct {
		id          uuid.UUID
		name        string
		admin, away bool
	}
	have := map[string]member{}
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.subject, u.id, u.name, u.is_admin, l.away FROM user_sso l JOIN users u ON u.id = l.user_id WHERE l.issuer = $1`, issuer)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sub string
		var m member
		if err := rows.Scan(&sub, &m.id, &m.name, &m.admin, &m.away); err != nil {
			return err
		}
		have[sub] = m
	}
	if err := rows.Err(); err != nil {
		return err
	}
	now := map[string]hostPerson{}
	for _, p := range people.Users {
		now[p.ID] = p
	}

	// 先升管理员再删人、降级，免得中间没有管理员；删人在改名、建新人之前，腾出名字
	for sub, m := range have {
		if p, ok := now[sub]; ok && p.Admin && !m.admin {
			if _, err := s.db.ExecContext(ctx, `UPDATE users SET is_admin = true WHERE id = $1`, m.id); err != nil {
				return err
			}
		}
	}
	for sub, m := range have {
		if !people.deleted(sub) {
			continue
		}
		if err := s.dropHostMember(ctx, m.id); errors.Is(err, ErrLastAdmin) {
			log.Printf("auth: %q was deleted in YesNAS but is the only admin here, kept", m.name)
		} else if err != nil {
			return fmt.Errorf("delete the member %q: %w", m.name, err)
		} else {
			log.Printf("auth: deleted the member %q, whose YesNAS account is gone", m.name)
		}
		delete(have, sub)
	}
	for sub, m := range have {
		p, ok := now[sub]
		if away := !ok || !p.May; away != m.away {
			if _, err := s.db.ExecContext(ctx, `UPDATE user_sso SET away = $3 WHERE issuer = $1 AND subject = $2`, issuer, sub, away); err != nil {
				return err
			}
			if away {
				if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = $1`, m.id); err != nil {
					return err
				}
			}
		}
		if !ok {
			continue
		}
		if m.admin && !p.Admin {
			if _, err := s.db.ExecContext(ctx, `UPDATE users SET is_admin = false
				WHERE id = $1 AND EXISTS (SELECT 1 FROM users WHERE is_admin AND id <> $1)`, m.id); err != nil {
				return err
			}
		}
		if p.Name != m.name && hostName(p.Name) {
			// 名字被别的成员占着时先不改，下次再试
			if _, err := s.db.ExecContext(ctx, `UPDATE users SET name = $2
				WHERE id = $1 AND NOT EXISTS (SELECT 1 FROM users WHERE lower(name) = lower($2) AND id <> $1)`, m.id, p.Name); err != nil {
				return err
			}
		}
	}
	for _, p := range people.Users {
		if _, ok := have[p.ID]; ok || !p.May || !hostName(p.Name) {
			continue
		}
		// 有同名的不会绑定（same）：要他自己输一次那个账号的密码
		if _, _, err := s.ssoUser(ctx, issuer, &idClaims{Sub: p.ID, Username: p.Name, Role: map[bool]string{true: "admin"}[p.Admin]}); err != nil {
			return err
		}
	}
	return nil
}

func hostName(name string) bool {
	n := utf8.RuneCountInString(name)
	return n > 0 && n <= maxHostName
}

// dropHostMember 删掉一个成员。他从 NAS 文件夹导入的照片先去掉（不会像手动删成员那样交给管理员，那是他自己的文件），
// 以前直接传进相册的才交给管理员
func (s *Service) dropHostMember(ctx context.Context, id uuid.UUID) error {
	var last bool
	if err := s.db.QueryRowContext(ctx, `SELECT is_admin AND NOT EXISTS (SELECT 1 FROM users o WHERE o.is_admin AND o.id <> u.id)
		FROM users u WHERE id = $1`, id).Scan(&last); err != nil {
		return err
	}
	if last {
		return ErrLastAdmin
	}
	if s.host != nil && s.host.leave != nil {
		if err := s.host.leave(ctx, id); err != nil {
			return err
		}
	}
	if err := s.DeleteUser(ctx, id); err != nil {
		return err
	}
	s.removeAvatarFile(id)
	return nil
}
