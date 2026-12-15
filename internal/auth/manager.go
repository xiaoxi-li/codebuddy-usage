package auth

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	cacheTTL       = 5 * time.Minute
	noAuthCacheTTL = time.Minute
	autoReadRetry  = time.Minute
	refreshMargin  = 24 * time.Hour
	profileMargin  = 48 * time.Hour
	profileRetry   = 12 * time.Hour
)

var productNames = []string{
	"Code",
	"Code - Insiders",
	"CodeBuddy",
	"CodeBuddy CN",
	"Trae",
	"Trae CN",
	"Cursor",
	"Kiro",
	"Qoder",
}

// Manager 实现持久化缓存 → 自动读取 → 手动 Token 的三级回退。
type Manager struct {
	mu                sync.Mutex
	cache             *AuthInfo
	cacheAt           time.Time
	store             TokenStore
	sources           []autoSource
	autoReadBlocked   bool
	autoReadBlockedAt time.Time
	lastAutoNote      string
	profileRefreshAt  time.Time
}

func NewManager(store TokenStore) *Manager {
	return &Manager{store: store, sources: defaultAutoSources()}
}

// Invalidate 清空鉴权缓存。allowCredentialRetry=true 时解除自动读取封锁。
func (m *Manager) Invalidate(allowCredentialRetry bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cache = nil
	m.cacheAt = time.Time{}
	if allowCredentialRetry {
		m.autoReadBlocked = false
		m.autoReadBlockedAt = time.Time{}
		m.lastAutoNote = ""
	}
	if m.store != nil {
		_ = m.store.Clear()
	}
}

// ResetAutoReadBlock 解除本次会话的自动读取封锁。
func (m *Manager) ResetAutoReadBlock() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoReadBlocked = false
	m.autoReadBlockedAt = time.Time{}
	m.lastAutoNote = ""
}

func avatarUsable(p Profile, now time.Time) bool {
	if p.AvatarURL == "" {
		return false
	}
	if p.AvatarExpiresAt == 0 {
		return true
	}
	return p.AvatarExpiresAt > now.UnixMilli()
}

func profileStale(p Profile, now time.Time) bool {
	if p.AvatarURL == "" || p.AvatarExpiresAt == 0 {
		return false
	}
	return time.Duration(p.AvatarExpiresAt-now.UnixMilli())*time.Millisecond < profileMargin
}

// autoReadAllowed 控制自动读取的节流：读取失败后短暂封锁，登录态变化后可在下一轮自动恢复。
func (m *Manager) autoReadAllowed(now time.Time) bool {
	if !m.autoReadBlocked {
		return true
	}
	if m.autoReadBlockedAt.IsZero() {
		return false
	}
	return now.Sub(m.autoReadBlockedAt) >= autoReadRetry
}

func (m *Manager) refreshProfileLocked(state *AuthInfo, now time.Time) {
	if !m.autoReadAllowed(now) || now.Sub(m.profileRefreshAt) < profileRetry {
		return
	}
	m.profileRefreshAt = now
	auto, note := m.readAutoTokenLocked(now)
	if auto == nil || auto.Profile.AvatarURL == "" {
		if note != "" {
			m.lastAutoNote = note
		}
		return
	}
	state.Profile = auto.Profile
	if m.store != nil && state.Token != "" {
		_ = m.store.Set(&CachedToken{
			Token: state.Token, ExpiresAt: state.ExpiresAt, Profile: state.Profile, Source: state.Source,
		})
	}
}

// Current 返回当前生效的鉴权状态。
func (m *Manager) Current(manualToken string) (*AuthInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()

	if m.cache != nil {
		ttl := cacheTTL
		if m.cache.Mode == ModeNone {
			ttl = noAuthCacheTTL
		}
		if now.Sub(m.cacheAt) < ttl {
			if m.cache.Mode != ModeNone && (!avatarUsable(m.cache.Profile, now) || profileStale(m.cache.Profile, now)) {
				m.refreshProfileLocked(m.cache, now)
			}
			copy := *m.cache
			return &copy, nil
		}
	}

	manualToken = strings.TrimSpace(manualToken)

	// 1. 持久化缓存
	var cachedFallback *AuthInfo
	if m.store != nil {
		cached, err := m.store.Get()
		if err == nil && cached != nil && cached.Token != "" {
			expiresAt := cached.ExpiresAt
			if expiresAt == 0 {
				expiresAt = JWTExpiry(cached.Token)
			}
			if expiresAt == 0 || expiresAt > now.UnixMilli() {
				profile := cached.Profile
				if profile.Nickname == "" {
					profile.Nickname = JWTNickname(cached.Token)
				}
				cachedInfo := &AuthInfo{
					Mode: ModeTokenAuto, Token: cached.Token,
					ExpiresAt: expiresAt, Profile: profile, Source: cached.Source,
				}
				if expiresAt == 0 || expiresAt > now.UnixMilli()+refreshMargin.Milliseconds() {
					m.cache = cachedInfo
					m.cacheAt = now
					if !avatarUsable(profile, now) {
						m.refreshProfileLocked(m.cache, now)
					}
					copy := *m.cache
					return &copy, nil
				}
				// 临近过期：先保留作为自动刷新失败时的降级凭据。
				cachedFallback = cachedInfo
			}
		}
	}

	// 2. 自动读取（VS Code / CodeBuddy CN / WorkBuddy 统一来源）
	if m.autoReadAllowed(now) {
		auto, note := m.readAutoTokenLocked(now)
		if auto != nil && auto.Token != "" {
			expiresAt := auto.ExpiresAt
			if expiresAt == 0 {
				expiresAt = JWTExpiry(auto.Token)
			}
			if expiresAt == 0 || expiresAt > now.UnixMilli() {
				profile := auto.Profile
				if profile.Nickname == "" {
					profile.Nickname = JWTNickname(auto.Token)
				}
				if m.store != nil {
					_ = m.store.Set(&CachedToken{
						Token: auto.Token, ExpiresAt: expiresAt, Profile: profile, Source: auto.Source,
					})
				}
				m.cache = &AuthInfo{
					Mode: ModeTokenAuto, Token: auto.Token,
					ExpiresAt: expiresAt, Profile: profile, Source: auto.Source,
				}
				m.cacheAt = now
				m.lastAutoNote = ""
				copy := *m.cache
				return &copy, nil
			}
			m.lastAutoNote = "auto token expired"
		} else {
			if note != "" {
				m.lastAutoNote = note
			}
			m.autoReadBlocked = true
			m.autoReadBlockedAt = now
		}
	}

	// 2.1 自动刷新失败时的降级：仍使用未过期的持久化缓存凭据。
	if cachedFallback != nil {
		m.cache = cachedFallback
		m.cacheAt = now
		if !avatarUsable(cachedFallback.Profile, now) {
			m.refreshProfileLocked(m.cache, now)
		}
		copy := *m.cache
		return &copy, nil
	}

	// 3. 手动 Token
	if manualToken != "" {
		expiresAt := JWTExpiry(manualToken)
		if expiresAt == 0 || expiresAt > now.UnixMilli() {
			m.cache = &AuthInfo{
				Mode: ModeTokenManual, Token: manualToken, ExpiresAt: expiresAt,
				Note: m.lastAutoNote, Profile: Profile{Nickname: JWTNickname(manualToken)},
			}
			m.cacheAt = now
			copy := *m.cache
			return &copy, nil
		}
		m.lastAutoNote = "manual token expired"
	}

	m.cache = &AuthInfo{Mode: ModeNone, Note: m.lastAutoNote}
	m.cacheAt = now
	copy := *m.cache
	return &copy, nil
}

// readAutoTokenLocked 遍历统一鉴权来源，返回第一个未过期的会话。
func (m *Manager) readAutoTokenLocked(now time.Time) (*sourceSession, string) {
	lastError := ""
	expiredNote := ""
	for _, src := range m.sources {
		if src.Read == nil {
			continue
		}
		sess, err := src.Read()
		if err != nil {
			if errors.Is(err, errSourceNotFound) {
				continue
			}
			slog.Warn("auth source failed", "source", src.Name, "error", err)
			if lastError == "" {
				lastError = src.Name + "：" + err.Error()
			}
			continue
		}
		if sess == nil || strings.TrimSpace(sess.Token) == "" {
			continue
		}
		expiresAt := sess.ExpiresAt
		if expiresAt == 0 {
			expiresAt = JWTExpiry(sess.Token)
		}
		if expiresAt != 0 && expiresAt <= now.UnixMilli() {
			expiredNote = src.Name + " 登录态已过期，请重新登录后再试"
			continue
		}
		sess.ExpiresAt = expiresAt
		if sess.Profile.Nickname == "" {
			sess.Profile.Nickname = JWTNickname(sess.Token)
		}
		if sess.Source == "" {
			sess.Source = src.Name
		}
		return sess, ""
	}
	if expiredNote != "" {
		return nil, expiredNote
	}
	if lastError != "" {
		return nil, "自动读取登录态失败：" + lastError
	}
	return nil, "未检测到 WorkBuddy / CodeBuddy CN / VS Code 登录态，请先登录任一客户端或手动粘贴 Token"
}

func readEncryptedSecret(dbPath, keyPattern string) ([]byte, bool) {
	raw, ok := ReadValueByKeyMatch(dbPath, func(key string) bool {
		return strings.Contains(key, keyPattern)
	})
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	var parsed struct {
		Data []int `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || len(parsed.Data) == 0 {
		return nil, false
	}
	out := make([]byte, len(parsed.Data))
	for i, b := range parsed.Data {
		if b < 0 || b > 255 {
			return nil, false
		}
		out[i] = byte(b)
	}
	return out, true
}

// AvatarUsable 供 UI 判断是否展示头像。
func AvatarUsable(p Profile) bool {
	return avatarUsable(p, time.Now())
}
