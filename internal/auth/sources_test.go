package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func resetWorkBuddyKeyState() {
	workBuddyKeyMu.Lock()
	defer workBuddyKeyMu.Unlock()
	workBuddyKey = nil
	workBuddyKeyID = ""
	workBuddyKeyErr = nil
	workBuddyKeyErrAt = time.Time{}
	workBuddyKeyUsed = false
}

func sealTestWBField(t *testing.T, key []byte, keyID, plaintext string) string {
	t.Helper()
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	sealed := gcm.Seal(nil, nonce, []byte(plaintext), buildWBAAD(keyID, 1))
	ct, tag := sealed[:len(sealed)-16], sealed[len(sealed)-16:]
	env := wbFieldEnvelope{
		Suite:      1,
		KeyID:      keyID,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		AuthTag:    base64.StdEncoding.EncodeToString(tag),
		Ciphertext: base64.StdEncoding.EncodeToString(ct),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func setupTestWorkBuddyKey(t *testing.T, secretString string) ([]byte, string) {
	t.Helper()
	resetWorkBuddyKeyState()
	derived := sha256.Sum256([]byte(secretString))
	keyID := deriveAtRestKeyID(derived[:])
	payload, _ := json.Marshal(workBuddyAtRestPayload{Version: 1, AtRestSecretKey: secretString})
	oldFetcher := workBuddyPayloadFetcher
	workBuddyPayloadFetcher = func() ([]byte, error) { return payload, nil }
	t.Cleanup(func() {
		workBuddyPayloadFetcher = oldFetcher
		resetWorkBuddyKeyState()
	})
	return derived[:], keyID
}

func TestWorkBuddyFieldEnvelopeDecrypt(t *testing.T) {
	secretRaw := make([]byte, 32)
	for i := range secretRaw {
		secretRaw[i] = byte(i + 1)
	}
	secretString := base64.StdEncoding.EncodeToString(secretRaw)
	key, keyID := setupTestWorkBuddyKey(t, secretString)

	env := sealTestWBField(t, key, keyID, "workbuddy-access-token")
	got, err := decryptWorkBuddyField(env)
	if err != nil {
		t.Fatalf("decrypt failed: %v", err)
	}
	if got != "workbuddy-access-token" {
		t.Fatalf("got %q", got)
	}

	tampered := env[:len(env)-4] + "AAAA"
	if _, err := decryptWorkBuddyField(tampered); err == nil {
		t.Fatal("tampered envelope should fail")
	}
}

func TestReadSharedAuthFileCodeBuddyCN(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cn.info")
	token := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"cn-user"}`)
	body := map[string]interface{}{
		"auth": map[string]interface{}{
			"accessToken": token,
			"expiresAt":   time.Now().Add(48 * time.Hour).UnixMilli(),
			"domain":      "www.codebuddy.cn",
		},
		"account": map[string]interface{}{
			"nickname":  "CN Nick",
			"avatarUrl": "https://example.com/a.jpg",
		},
		// 顶层是 "uid+JWT" 形式，应优先使用 auth.accessToken。
		"accessToken": "uid+" + token,
	}
	raw, _ := json.Marshal(body)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := readSharedAuthFile(path, "CodeBuddy CN", false)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != token || sess.Source != "CodeBuddy CN" || sess.Profile.Nickname != "CN Nick" {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if sess.ExpiresAt == 0 {
		t.Fatal("expiresAt should be populated")
	}
}

func TestReadSharedAuthFileCodeBuddyCNConvertedTokenFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cn-converted.info")
	token := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"cn"}`)
	body := map[string]interface{}{
		"token":   "17ab27f5-e844-42e9-95fc-8d36ed07b385+" + token,
		"account": map[string]interface{}{"nickname": "QIN"},
	}
	raw, _ := json.Marshal(body)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := readSharedAuthFile(path, "CodeBuddy CN", false)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != token {
		t.Fatalf("token should be normalized, got prefix %q", sess.Token[:10])
	}
	if sess.ExpiresAt != JWTExpiry(token) {
		t.Fatalf("expiresAt = %d, want JWT exp %d", sess.ExpiresAt, JWTExpiry(token))
	}
}

func TestReadSharedAuthFileWorkBuddyPlaintextAndEncrypted(t *testing.T) {
	secretRaw := make([]byte, 32)
	for i := range secretRaw {
		secretRaw[i] = byte(i + 7)
	}
	secretString := base64.StdEncoding.EncodeToString(secretRaw)
	key, keyID := setupTestWorkBuddyKey(t, secretString)

	dir := t.TempDir()
	plainPath := filepath.Join(dir, "wb-plain.info")
	plainToken := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"wb"}`)
	raw, _ := json.Marshal(map[string]interface{}{
		"auth":    map[string]interface{}{"accessToken": plainToken, "expiresAt": JWTExpiry(plainToken)},
		"account": map[string]interface{}{"nickname": "WB User", "avatarUrl": "https://example.com/wb.jpg"},
	})
	if err := os.WriteFile(plainPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := readSharedAuthFile(plainPath, "WorkBuddy", true)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != plainToken || sess.Profile.Nickname != "WB User" {
		t.Fatalf("unexpected plain session: %+v", sess)
	}

	encPath := filepath.Join(dir, "wb-enc.info")
	encToken := makeJWT(`{"exp":` + itoa(time.Now().Add(72*time.Hour).Unix()) + `,"nickname":"wb-enc"}`)
	raw, _ = json.Marshal(map[string]interface{}{
		"auth": map[string]interface{}{
			"accessToken": map[string]interface{}{
				"$wbEncrypted": 1,
				"envelope":     sealTestWBField(t, key, keyID, encToken),
			},
			"expiresAt": JWTExpiry(encToken),
		},
		"account": map[string]interface{}{
			"nickname": map[string]interface{}{
				"$wbEncrypted": 1,
				"envelope":     sealTestWBField(t, key, keyID, "Encrypted Nick"),
			},
			"avatarUrl": "https://example.com/enc.jpg",
		},
	})
	if err := os.WriteFile(encPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err = readSharedAuthFile(encPath, "WorkBuddy", true)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != encToken || sess.Profile.Nickname != "Encrypted Nick" {
		t.Fatalf("unexpected encrypted session: %+v", sess)
	}
}

func TestManagerAutoSourceExpiredFallbackAndErrors(t *testing.T) {
	store := &memoryStore{}
	mgr := NewManager(store)
	expired := makeJWT(`{"exp":` + itoa(time.Now().Add(-time.Hour).Unix()) + `}`)
	valid := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"ok"}`)
	var calls []string
	mgr.sources = []autoSource{
		{Name: "Expired", Read: func() (*sourceSession, error) {
			calls = append(calls, "expired")
			return &sourceSession{Token: expired, Source: "Expired"}, nil
		}},
		{Name: "Broken", Read: func() (*sourceSession, error) {
			calls = append(calls, "broken")
			return nil, os.ErrPermission
		}},
		{Name: "Missing", Read: func() (*sourceSession, error) {
			calls = append(calls, "missing")
			return nil, errSourceNotFound
		}},
		{Name: "Valid", Read: func() (*sourceSession, error) {
			calls = append(calls, "valid")
			return &sourceSession{Token: valid, Source: "WorkBuddy"}, nil
		}},
	}
	info, err := mgr.Current("")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != ModeTokenAuto || info.Token != valid || info.Source != "WorkBuddy" {
		t.Fatalf("unexpected auth info: %+v", info)
	}
	if info.Profile.Nickname != "ok" {
		t.Fatalf("nickname = %q", info.Profile.Nickname)
	}
	if len(calls) != 4 {
		t.Fatalf("expected all prior sources attempted, calls=%v", calls)
	}
	if store.data == nil || store.data.Token != valid || store.data.Source != "WorkBuddy" {
		t.Fatalf("token not cached: %+v", store.data)
	}
}

func TestManagerManualTokenAndRecoveryAfterFailure(t *testing.T) {
	store := &memoryStore{}
	mgr := NewManager(store)
	var current *sourceSession
	mgr.sources = []autoSource{{
		Name: "WorkBuddy",
		Read: func() (*sourceSession, error) {
			if current == nil {
				return nil, errSourceNotFound
			}
			return current, nil
		},
	}}

	// 自动来源缺失时降级到手动 Token。
	manual := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `}`)
	info, err := mgr.Current(manual)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != ModeTokenManual || info.Token != manual {
		t.Fatalf("expected manual mode, got %+v", info)
	}
	if info.Note == "" {
		t.Fatal("manual fallback should keep auto-read note")
	}

	// 登录完成后，封锁到期自动重试应能获取新登录态。
	mgr.mu.Lock()
	mgr.cache = nil
	mgr.autoReadBlockedAt = time.Now().Add(-2 * autoReadRetry)
	mgr.mu.Unlock()
	current = &sourceSession{Token: makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"late"}`), Source: "WorkBuddy"}
	info, err = mgr.Current(manual)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != ModeTokenAuto || info.Source != "WorkBuddy" || info.Profile.Nickname != "late" {
		t.Fatalf("expected auto login detection, got %+v", info)
	}
}

func TestManagerFallsBackToValidCachedToken(t *testing.T) {
	store := &memoryStore{}
	// 23h 后过期：不足 24h 刷新阈值，但仍可用。
	token := makeJWT(`{"exp":` + itoa(time.Now().Add(23*time.Hour).Unix()) + `,"nickname":"cached"}`)
	store.data = &CachedToken{Token: token, ExpiresAt: JWTExpiry(token)}
	mgr := NewManager(store)
	mgr.sources = []autoSource{{
		Name: "WorkBuddy",
		Read: func() (*sourceSession, error) { return nil, errSourceNotFound },
	}}
	info, err := mgr.Current("")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != ModeTokenAuto || info.Token != token || info.Profile.Nickname != "cached" {
		t.Fatalf("expected cached token fallback, got %+v", info)
	}
}

func TestManagerNoCredentialsReturnsNote(t *testing.T) {
	mgr := NewManager(&memoryStore{})
	mgr.sources = []autoSource{{
		Name: "WorkBuddy",
		Read: func() (*sourceSession, error) { return nil, errSourceNotFound },
	}, {
		Name: "CodeBuddy CN",
		Read: func() (*sourceSession, error) { return nil, errSourceNotFound },
	}}
	info, err := mgr.Current("")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != ModeNone || info.Note == "" {
		t.Fatalf("expected none mode with note, got %+v", info)
	}
}

func TestDiscoverSharedAuthFilesRenamedAndAlternateDir(t *testing.T) {
	dir := t.TempDir()
	token := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"renamed"}`)
	write := func(name string, body interface{}) string {
		path := filepath.Join(dir, name)
		raw, _ := json.Marshal(body)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("workbuddy-enterprise.info", map[string]interface{}{
		"auth":    map[string]interface{}{"accessToken": token, "domain": "www.workbuddy.cn"},
		"account": map[string]interface{}{"nickname": "Enterprise"},
	})
	write("workbuddy-desktop.info", map[string]interface{}{
		"auth": map[string]interface{}{"accessToken": token, "domain": "www.workbuddy.cn"},
	})
	write("Tencent-Cloud.genie-ide-cn@codebuddycn.info", map[string]interface{}{
		"id":   "Tencent-Cloud.genie-ide-cn",
		"auth": map[string]interface{}{"accessToken": token, "domain": "www.codebuddy.cn"},
	})
	write("unrelated.info", map[string]interface{}{"auth": map[string]interface{}{"domain": "example.com"}})

	files := discoverSharedAuthFiles([]string{dir}, workBuddyInfoFile, isWorkBuddyAuthFile)
	if len(files) != 2 {
		t.Fatalf("expected 2 workbuddy auth files, got %d", len(files))
	}
	if files[0].name != workBuddyInfoFile {
		t.Fatalf("primary auth file should sort first, got %s", files[0].name)
	}
	if !isCodeBuddyCNAuthFile(filepath.Join(dir, "Tencent-Cloud.genie-ide-cn@codebuddycn.info"), "Tencent-Cloud.genie-ide-cn@codebuddycn.info") {
		t.Fatal("codebuddy cn auth file should be classified")
	}
	if isWorkBuddyAuthFile(filepath.Join(dir, "Tencent-Cloud.genie-ide-cn@codebuddycn.info"), "Tencent-Cloud.genie-ide-cn@codebuddycn.info") {
		t.Fatal("codebuddy cn auth file should not be classified as workbuddy")
	}

	// 不同版本可能使用不同 auth 文件名或产品目录，读取逻辑应能自动发现。
	localDir := filepath.Join(t.TempDir(), "Local")
	altDir := filepath.Join(localDir, "WorkBuddy", "Data", "Public", "auth")
	if err := os.MkdirAll(altDir, 0o700); err != nil {
		t.Fatal(err)
	}
	altToken := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"alt"}`)
	raw, _ := json.Marshal(map[string]interface{}{
		"auth":    map[string]interface{}{"accessToken": altToken, "domain": "www.workbuddy.cn"},
		"account": map[string]interface{}{"nickname": "Alt"},
	})
	if err := os.WriteFile(filepath.Join(altDir, "workbuddy-desktop.info"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCALAPPDATA", localDir)
	t.Setenv("APPDATA", filepath.Join(t.TempDir(), "Roaming"))
	t.Setenv("USERPROFILE", filepath.Join(t.TempDir(), "Home"))
	sess, err := readWorkBuddySharedSession()
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != altToken || sess.Profile.Nickname != "Alt" {
		t.Fatalf("unexpected alt session: %+v", sess)
	}
}

func TestReadSharedAuthFileNestedSchemaFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested.info")
	token := makeJWT(`{"exp":` + itoa(time.Now().Add(48*time.Hour).Unix()) + `,"nickname":"nested"}`)
	raw, _ := json.Marshal(map[string]interface{}{
		"session": map[string]interface{}{
			"accessToken": token,
		},
		"profile": map[string]interface{}{
			"nickname":  "Nested User",
			"avatarUrl": "https://example.com/n.jpg",
		},
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := readSharedAuthFile(path, "WorkBuddy", true)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token != token || sess.Profile.Nickname != "Nested User" || sess.Profile.AvatarURL == "" {
		t.Fatalf("unexpected session: %+v", sess)
	}
}

func TestWorkBuddyExecutablePathHelpers(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "WorkBuddy.exe")
	if err := os.WriteFile(exe, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := parseExecutablePath(`"` + exe + `",0`); got != exe {
		t.Fatalf("parseExecutablePath got %q", got)
	}
	if got := workBuddyExeFromInstallDir(`"` + dir + `"`); got != exe {
		t.Fatalf("workBuddyExeFromInstallDir got %q", got)
	}
	if got := workBuddyExeFromCommand(`"` + exe + `" --uninstall`); got != exe {
		t.Fatalf("workBuddyExeFromCommand got %q", got)
	}
	if got := workBuddyExeFromCommand(`"` + filepath.Join(dir, "Uninstall WorkBuddy.exe") + `" /currentuser`); got != exe {
		t.Fatalf("workBuddyExeFromCommand uninstall got %q", got)
	}
}

func TestResolveWorkBuddyRuntimeExecutableVersionedLayout(t *testing.T) {
	root := t.TempDir()
	launcher := filepath.Join(root, "WorkBuddy.exe")
	if err := os.WriteFile(launcher, []byte("launcher"), 0o600); err != nil {
		t.Fatal(err)
	}
	v1 := filepath.Join(root, "versions", "5.11.3")
	v2 := filepath.Join(root, "versions", "5.13.1")
	for _, dir := range []string{v1, v2} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(v1, "WorkBuddy-app.exe"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	newest := filepath.Join(v2, "WorkBuddy-app.exe")
	if err := os.WriteFile(newest, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveWorkBuddyRuntimeExecutable(launcher); got != newest {
		t.Fatalf("got %q, want newest runtime exe %q", got, newest)
	}
}

func TestHostCandidatesCoverWorkBuddyAndCodeBuddyCNKeys(t *testing.T) {
	found := map[string]hostCandidate{}
	for _, h := range hostCandidates() {
		found[h.label] = h
	}
	for _, label := range []string{"WorkBuddy", "CodeBuddy CN"} {
		h, ok := found[label]
		if !ok {
			t.Fatalf("missing host candidate %s", label)
		}
		hasKey := false
		for _, p := range h.keyPatterns {
			if p == codeBuddyCNAuthKey {
				hasKey = true
			}
		}
		if !hasKey {
			t.Fatalf("%s should support %s", label, codeBuddyCNAuthKey)
		}
	}
}
