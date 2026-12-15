package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	workBuddyNotFoundLogged   sync.Once
	codeBuddyCNNotFoundLogged sync.Once
)

// errSourceNotFound 表示该鉴权来源在当前机器上不存在或不可用，用于与其他读取错误区分。
var errSourceNotFound = errors.New("auth source not found")

// sourceSession 是单个鉴权来源读取到的会话信息。
type sourceSession struct {
	Token     string
	ExpiresAt int64 // 毫秒时间戳，0 表示未知
	Profile   Profile
	Source    string
}

// autoSource 抽象一个自动鉴权来源（VS Code 宿主 / WorkBuddy / CodeBuddy CN）。
type autoSource struct {
	Name string
	Read func() (*sourceSession, error)
}

const (
	accessTokenKey       = "Tencent-Cloud.coding-copilot.new.accessToken"
	codeBuddyCNAuthKey   = "planning-genie.new.accessTokencn"
	codeBuddyCNInfoFile  = "Tencent-Cloud.genie-ide-cn@codebuddycn.info"
	workBuddyInfoFile    = "workbuddy-desktop.info"
	codeBuddyCNSharedDir = "CodeBuddyExtension"
)

type hostCandidate struct {
	label          string
	dbPath         string
	localStatePath string
	keyPatterns    []string
}

func hostCandidates() []hostCandidate {
	appData := AppDataDir()
	out := make([]hostCandidate, 0, len(productNames)+1)
	for _, name := range productNames {
		out = append(out, newHostCandidate(appData, name))
	}
	// WorkBuddy 桌面端早期/IDE 形态同样使用 state.vscdb 存储登录态。
	out = append(out, newHostCandidate(appData, "WorkBuddy"))
	return out
}

func newHostCandidate(appData, name string) hostCandidate {
	patterns := []string{accessTokenKey, codeBuddyCNAuthKey}
	if name == "CodeBuddy CN" || name == "WorkBuddy" {
		// 两个客户端的新版本都优先使用 planning-genie.new.accessTokencn。
		patterns = []string{codeBuddyCNAuthKey, accessTokenKey}
	}
	return hostCandidate{
		label:          name,
		dbPath:         filepath.Join(appData, name, "User", "globalStorage", "state.vscdb"),
		localStatePath: filepath.Join(appData, name, "Local State"),
		keyPatterns:    patterns,
	}
}

// LocalAppDataDir 返回本机 LocalAppData 路径。
func LocalAppDataDir() string {
	if p := os.Getenv("LOCALAPPDATA"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "AppData", "Local")
}

func sharedAuthDir() string {
	return filepath.Join(LocalAppDataDir(), codeBuddyCNSharedDir, "Data", "Public", "auth")
}

// sharedAuthDirs 返回共享登录文件可能所在的所有目录。
// 不同 WorkBuddy / CodeBuddy 版本或安装渠道的产品数据目录名可能不同，
// 因此除默认目录外还会探测常见目录以及 LocalAppData/AppData 下的 *\Data\Public\auth、*\auth。
func sharedAuthDirs() []string {
	local := LocalAppDataDir()
	app := AppDataDir()
	home, _ := os.UserHomeDir()
	dirs := []string{
		sharedAuthDir(),
		filepath.Join(local, "WorkBuddy", "Data", "Public", "auth"),
		filepath.Join(local, "WorkBuddy", "auth"),
		filepath.Join(local, "CodeBuddy", "Data", "Public", "auth"),
		filepath.Join(app, "WorkBuddy", "Data", "Public", "auth"),
		filepath.Join(app, "WorkBuddy", "auth"),
		filepath.Join(app, "WorkBuddy", "User", "globalStorage"),
		filepath.Join(home, ".workbuddy", "Data", "Public", "auth"),
		filepath.Join(home, ".workbuddy", "auth"),
		filepath.Join(home, ".workbuddy", "storage", "auth"),
		filepath.Join(home, ".workbuddy", "storage", "skeleton", "auth"),
		filepath.Join(home, ".codebuddy", "Data", "Public", "auth"),
		filepath.Join(home, ".codebuddy", "auth"),
	}
	globs := []string{
		filepath.Join(local, "*", "Data", "Public", "auth"),
		filepath.Join(local, "*", "auth"),
		filepath.Join(app, "*", "Data", "Public", "auth"),
		filepath.Join(app, "*", "auth"),
	}
	for _, pattern := range globs {
		if matches, err := filepath.Glob(pattern); err == nil {
			dirs = append(dirs, matches...)
		}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		clean := filepath.Clean(dir)
		key := strings.ToLower(clean)
		if clean == "." || clean == "" || seen[key] {
			continue
		}
		if info, err := os.Stat(clean); err != nil || !info.IsDir() {
			continue
		}
		seen[key] = true
		out = append(out, clean)
	}
	return out
}

type authFileCandidate struct {
	path    string
	name    string
	modTime time.Time
}

// discoverSharedAuthFiles 在各个候选 auth 目录中挑选符合 matcher 的 *.info 文件，按最近修改时间倒序。
func discoverSharedAuthFiles(dirs []string, expected string, matcher func(path, name string) bool) []authFileCandidate {
	var out []authFileCandidate
	seen := map[string]bool{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".info") {
				continue
			}
			path := filepath.Join(dir, name)
			key := strings.ToLower(path)
			if seen[key] {
				continue
			}
			if !matcher(path, name) {
				continue
			}
			seen[key] = true
			info, err := entry.Info()
			modTime := time.Time{}
			if err == nil {
				modTime = info.ModTime()
			}
			out = append(out, authFileCandidate{path: path, name: name, modTime: modTime})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		iPrimary := strings.EqualFold(out[i].name, expected)
		jPrimary := strings.EqualFold(out[j].name, expected)
		if iPrimary != jPrimary {
			return iPrimary
		}
		return out[i].modTime.After(out[j].modTime)
	})
	return out
}

// peekSharedAuthMeta 只读取判定来源所需的少量字段。
func peekSharedAuthMeta(path string) (id, domain string, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	var head struct {
		ID   string `json:"id"`
		Auth struct {
			Domain string `json:"domain"`
		} `json:"auth"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return "", "", false
	}
	return head.ID, head.Auth.Domain, true
}

// looksLikeAuthSessionFile 判断文件是否为带 auth 字段的登录会话 JSON。
func looksLikeAuthSessionFile(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 4<<20 {
		return false
	}
	var head struct {
		Auth json.RawMessage `json:"auth"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return false
	}
	trimmed := strings.TrimSpace(string(head.Auth))
	return trimmed != "" && trimmed != "null" && strings.HasPrefix(trimmed, "{")
}

func isWorkBuddyAuthFile(path, name string) bool {
	lowerName := strings.ToLower(name)
	if strings.Contains(lowerName, "workbuddy") {
		return true
	}
	id, domain, ok := peekSharedAuthMeta(path)
	if !ok {
		return false
	}
	lowerID := strings.ToLower(id)
	lowerDomain := strings.ToLower(domain)
	return strings.Contains(lowerID, "workbuddy") || strings.Contains(lowerDomain, "workbuddy")
}

func isCodeBuddyCNAuthFile(path, name string) bool {
	lowerName := strings.ToLower(name)
	if strings.Contains(lowerName, "codebuddycn") {
		return true
	}
	id, domain, ok := peekSharedAuthMeta(path)
	if !ok {
		return false
	}
	lowerID := strings.ToLower(id)
	lowerDomain := strings.ToLower(domain)
	if strings.Contains(lowerID, "workbuddy") || strings.Contains(lowerDomain, "workbuddy") {
		return false
	}
	return strings.Contains(lowerID, "codebuddy") || strings.Contains(lowerID, "genie-ide-cn") ||
		strings.Contains(lowerDomain, "codebuddy.cn") || strings.Contains(lowerDomain, "codebuddy.ai")
}

// defaultAutoSources 按优先级返回所有自动鉴权来源：
// 优先读取 WorkBuddy / CodeBuddy CN 客户端登录文件，再回退到原有 VS Code 宿主候选。
func defaultAutoSources() []autoSource {
	return []autoSource{
		{Name: "WorkBuddy", Read: readWorkBuddySharedSession},
		{Name: "CodeBuddy CN", Read: readCodeBuddyCNSharedSession},
		{Name: "VS Code", Read: readVSCodeSession},
	}
}

// readVSCodeSession 遍历 VS Code 宿主候选，读取并解密会话明文。
func readVSCodeSession() (*sourceSession, error) {
	sawDB := false
	sawSecret := false
	lastError := ""
	for _, host := range hostCandidates() {
		if _, err := os.Stat(host.dbPath); err != nil {
			continue
		}
		sawDB = true
		var key []byte
		keyLoaded := false
		keyErr := error(nil)
		for _, pattern := range host.keyPatterns {
			enc, ok := readEncryptedSecret(host.dbPath, pattern)
			if !ok || len(enc) == 0 {
				continue
			}
			sawSecret = true
			if !keyLoaded {
				key, keyErr = ReadWindowsKey(host.localStatePath)
				keyLoaded = true
			}
			if keyErr != nil {
				lastError = keyErr.Error()
				continue
			}
			plain, err := DecryptV10GCM(enc, key)
			if err != nil {
				lastError = fmt.Sprintf("%s 会话解密失败", host.label)
				continue
			}
			token := ExtractAccessToken(plain)
			if token == "" {
				lastError = fmt.Sprintf("%s 会话中未找到 accessToken", host.label)
				continue
			}
			return &sourceSession{
				Token:   token,
				Profile: ExtractProfile(plain),
				Source:  host.label,
			}, nil
		}
	}
	if !sawDB || !sawSecret {
		return nil, errSourceNotFound
	}
	if lastError == "" {
		lastError = "未找到可用的 VS Code 登录态"
	}
	return nil, errors.New(lastError)
}

func readCodeBuddyCNSharedSession() (*sourceSession, error) {
	files := discoverSharedAuthFiles(sharedAuthDirs(), codeBuddyCNInfoFile, isCodeBuddyCNAuthFile)
	if len(files) == 0 {
		codeBuddyCNNotFoundLogged.Do(func() {
			slog.Warn("CodeBuddy CN auth file not found", "searched_dirs", sharedAuthDirs())
		})
	}
	lastErr := error(errSourceNotFound)
	for _, file := range files {
		sess, err := readSharedAuthFile(file.path, "CodeBuddy CN", false)
		if err == nil {
			return sess, nil
		}
		if !errors.Is(err, errSourceNotFound) {
			slog.Warn("CodeBuddy CN auth file read failed", "path", file.path, "error", err)
			if errors.Is(lastErr, errSourceNotFound) {
				lastErr = err
			}
		}
	}
	return nil, lastErr
}

func readWorkBuddySharedSession() (*sourceSession, error) {
	dirs := sharedAuthDirs()
	files := discoverSharedAuthFiles(dirs, workBuddyInfoFile, isWorkBuddyAuthFile)
	if len(files) == 0 {
		// 兜底：部分版本可能使用未知的 auth id 且缺少 domain 标识，按 auth JSON 结构识别。
		files = discoverSharedAuthFiles(dirs, "", func(path, name string) bool {
			if strings.Contains(strings.ToLower(name), "codebuddycn") || isCodeBuddyCNAuthFile(path, name) {
				return false
			}
			return looksLikeAuthSessionFile(path)
		})
	}
	if len(files) == 0 {
		workBuddyNotFoundLogged.Do(func() {
			slog.Warn("WorkBuddy auth file not found", "searched_dirs", dirs)
		})
	}
	lastErr := error(errSourceNotFound)
	for _, file := range files {
		sess, err := readSharedAuthFile(file.path, "WorkBuddy", true)
		if err == nil {
			if sess.Profile.Nickname == "" || sess.Profile.AvatarURL == "" {
				applyWorkBuddyAccountSnapshot(&sess.Profile)
			}
			return sess, nil
		}
		if !errors.Is(err, errSourceNotFound) {
			slog.Warn("WorkBuddy auth file read failed", "path", file.path, "error", err)
			if errors.Is(lastErr, errSourceNotFound) {
				lastErr = err
			}
		}
	}
	// 共享 auth 文件缺失或不可用时，尝试兼容旧版 WorkBuddy IDE 的 state.vscdb。
	if legacy, legacyErr := readLegacyWorkBuddySession(); legacyErr == nil && legacy != nil {
		return legacy, nil
	}
	return nil, lastErr
}

func readLegacyWorkBuddySession() (*sourceSession, error) {
	home, _ := os.UserHomeDir()
	bases := []string{AppDataDir(), LocalAppDataDir()}
	if home != "" {
		bases = append(bases, filepath.Join(home, ".workbuddy"))
	}
	for _, base := range bases {
		for _, name := range []string{"WorkBuddy", "WorkBuddy CN"} {
			host := newHostCandidate(base, name)
			if _, err := os.Stat(host.dbPath); err != nil {
				continue
			}
			enc, ok := readEncryptedSecret(host.dbPath, codeBuddyCNAuthKey)
			if !ok {
				enc, ok = readEncryptedSecret(host.dbPath, accessTokenKey)
			}
			if !ok {
				continue
			}
			key, err := ReadWindowsKey(host.localStatePath)
			if err != nil {
				continue
			}
			plain, err := DecryptV10GCM(enc, key)
			if err != nil {
				continue
			}
			token := ExtractAccessToken(plain)
			if token == "" {
				continue
			}
			return &sourceSession{Token: token, Profile: ExtractProfile(plain), Source: "WorkBuddy"}, nil
		}
	}
	return nil, errSourceNotFound
}

// sharedAuthFile 同时兼容 CodeBuddy CN 与 WorkBuddy 的共享 auth JSON 结构。
type sharedAuthFile struct {
	Auth struct {
		AccessToken json.RawMessage `json:"accessToken"`
		ExpiresAt   int64           `json:"expiresAt"`
		Domain      string          `json:"domain"`
	} `json:"auth"`
	Account struct {
		Nickname  json.RawMessage `json:"nickname"`
		AvatarURL json.RawMessage `json:"avatarUrl"`
	} `json:"account"`
	AccessToken json.RawMessage `json:"accessToken"`
	Token       json.RawMessage `json:"token"`
}

// readSharedAuthFile 解析共享 auth 文件；allowEncrypted=true 时支持解密 WorkBuddy 的字段信封。
func readSharedAuthFile(path, sourceName string, allowEncrypted bool) (*sourceSession, error) {
	var raw []byte
	var err error
	var parsed sharedAuthFile
	// 客户端刷新登录态时可能瞬时重写文件，读取/解析失败时短暂重试一次。
	for attempt := 0; attempt < 2; attempt++ {
		raw, err = os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, errSourceNotFound
			}
			if attempt == 0 {
				time.Sleep(80 * time.Millisecond)
				continue
			}
			return nil, fmt.Errorf("读取登录文件失败: %w", err)
		}
		if err = json.Unmarshal(raw, &parsed); err == nil {
			break
		}
		if attempt == 0 {
			time.Sleep(80 * time.Millisecond)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("登录文件格式无效: %w", err)
	}

	var decrypt func(string) (string, error)
	if allowEncrypted {
		decrypt = decryptWorkBuddyField
	}

	var tokenErr error
	token := ""
	for _, rawToken := range []json.RawMessage{parsed.Auth.AccessToken, parsed.Token, parsed.AccessToken} {
		trimmed := strings.TrimSpace(string(rawToken))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		value, err := decodeAuthString(rawToken, decrypt)
		if err != nil {
			if tokenErr == nil {
				tokenErr = err
			}
			continue
		}
		if value != "" {
			token = value
			tokenErr = nil
			break
		}
	}
	if token == "" {
		// 兼容不同版本的 JSON 结构变化，递归查找 accessToken 字段。
		if generic := findGenericAccessToken(raw, decrypt); generic != "" {
			token = generic
			tokenErr = nil
		}
	}
	if token == "" && tokenErr != nil {
		return nil, fmt.Errorf("登录凭据解析失败: %w", tokenErr)
	}
	token = normalizeAccessToken(token)
	if token == "" {
		return nil, errors.New("登录文件中未找到 accessToken")
	}

	profile := Profile{}
	if nickname, err := decodeAuthString(parsed.Account.Nickname, decrypt); err == nil {
		profile.Nickname = nickname
	}
	if avatar, err := decodeAuthString(parsed.Account.AvatarURL, decrypt); err == nil {
		profile.AvatarURL = avatar
		profile.AvatarExpiresAt = avatarExpiry(avatar)
	}
	if profile.Nickname == "" || profile.AvatarURL == "" {
		genericProfile := findGenericProfile(raw, decrypt)
		if profile.Nickname == "" {
			profile.Nickname = genericProfile.Nickname
		}
		if profile.AvatarURL == "" {
			profile.AvatarURL = genericProfile.AvatarURL
			profile.AvatarExpiresAt = genericProfile.AvatarExpiresAt
		}
	}
	expiresAt := parsed.Auth.ExpiresAt
	if expiresAt == 0 {
		expiresAt = JWTExpiry(token)
	}
	return &sourceSession{
		Token:     token,
		ExpiresAt: expiresAt,
		Profile:   profile,
		Source:    sourceName,
	}, nil
}

// findGenericAccessToken 递归兼容不同版本 auth JSON 的字段结构。
func findGenericAccessToken(raw []byte, decrypt func(string) (string, error)) string {
	var root interface{}
	if json.Unmarshal(raw, &root) != nil {
		return ""
	}
	return findAccessTokenValue(root, decrypt)
}

func findAccessTokenValue(v interface{}, decrypt func(string) (string, error)) string {
	switch x := v.(type) {
	case map[string]interface{}:
		for k, val := range x {
			lk := strings.ToLower(k)
			if lk == "accesstoken" || lk == "access_token" {
				if s, ok := decodeGenericAuthValue(val, decrypt); ok {
					if s = strings.TrimSpace(s); s != "" {
						return s
					}
				}
			}
		}
		for _, val := range x {
			if s := findAccessTokenValue(val, decrypt); s != "" {
				return s
			}
		}
		for k, val := range x {
			if strings.ToLower(k) == "token" {
				if s, ok := decodeGenericAuthValue(val, decrypt); ok {
					s = strings.TrimSpace(s)
					if strings.HasPrefix(s, "eyJ") || strings.Contains(s, "+eyJ") {
						return s
					}
				}
			}
		}
	case []interface{}:
		for _, val := range x {
			if s := findAccessTokenValue(val, decrypt); s != "" {
				return s
			}
		}
	}
	return ""
}

func decodeGenericAuthValue(v interface{}, decrypt func(string) (string, error)) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case map[string]interface{}:
		if env, ok := x["envelope"].(string); ok && env != "" {
			if decrypt == nil {
				return "", false
			}
			s, err := decrypt(env)
			if err != nil {
				return "", false
			}
			return s, true
		}
		for _, key := range []string{"value", "token", "accessToken", "access_token"} {
			if val, ok := x[key]; ok {
				if s, ok := decodeGenericAuthValue(val, decrypt); ok {
					return s, true
				}
			}
		}
	}
	return "", false
}

func findGenericProfile(raw []byte, decrypt func(string) (string, error)) Profile {
	var root interface{}
	if json.Unmarshal(raw, &root) != nil {
		return Profile{}
	}
	var result Profile
	walkGenericProfile(root, decrypt, &result)
	return result
}

func walkGenericProfile(v interface{}, decrypt func(string) (string, error), result *Profile) {
	switch x := v.(type) {
	case map[string]interface{}:
		for k, val := range x {
			lk := strings.ToLower(k)
			if lk == "nickname" && result.Nickname == "" {
				if s, ok := decodeGenericAuthValue(val, decrypt); ok {
					result.Nickname = s
				}
			}
			if lk == "avatarurl" && result.AvatarURL == "" {
				if s, ok := decodeGenericAuthValue(val, decrypt); ok && s != "" {
					result.AvatarURL = s
					result.AvatarExpiresAt = avatarExpiry(s)
				}
			}
		}
		for _, val := range x {
			walkGenericProfile(val, decrypt, result)
		}
	case []interface{}:
		for _, val := range x {
			walkGenericProfile(val, decrypt, result)
		}
	}
}

// decodeAuthString 支持普通字符串与 WorkBuddy 字段信封（{"$wbEncrypted":1,"envelope":"..."}）。
func decodeAuthString(raw json.RawMessage, decrypt func(string) (string, error)) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var wrapper struct {
		WBEncrypted int    `json:"$wbEncrypted"`
		Envelope    string `json:"envelope"`
		Token       string `json:"token"`
		Value       string `json:"value"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return "", errors.New("字段格式无效")
	}
	if wrapper.Envelope != "" {
		if decrypt == nil {
			return "", errors.New("凭据已加密，无法直接读取")
		}
		return decrypt(wrapper.Envelope)
	}
	if wrapper.Token != "" {
		return wrapper.Token, nil
	}
	if wrapper.Value != "" {
		return wrapper.Value, nil
	}
	return "", errors.New("字段格式无效")
}

// normalizeAccessToken 兼容 CodeBuddy CN 顶层 accessToken 的 "uid+JWT" 形式。
func normalizeAccessToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	if strings.HasPrefix(token, "eyJ") {
		return token
	}
	if idx := strings.Index(token, "+eyJ"); idx >= 0 {
		return token[idx+1:]
	}
	return token
}

// applyWorkBuddyAccountSnapshot 在共享 auth 文件缺少账号信息时，用 WorkBuddy 的账号快照补全展示信息。
func applyWorkBuddyAccountSnapshot(profile *Profile) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	raw, err := os.ReadFile(filepath.Join(home, ".workbuddy", "storage", "skeleton", "account-snapshot.json"))
	if err != nil {
		return
	}
	var snap struct {
		Primary struct {
			Nickname  string `json:"nickname"`
			AvatarURL string `json:"avatarUrl"`
		} `json:"primary"`
	}
	if json.Unmarshal(raw, &snap) != nil {
		return
	}
	if profile.Nickname == "" {
		profile.Nickname = snap.Primary.Nickname
	}
	if profile.AvatarURL == "" {
		profile.AvatarURL = snap.Primary.AvatarURL
		profile.AvatarExpiresAt = avatarExpiry(profile.AvatarURL)
	}
}
