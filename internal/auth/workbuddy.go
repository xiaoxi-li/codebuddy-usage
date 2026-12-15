package auth

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// WorkBuddy 桌面端字段加密使用 WB-AAD / AES-256-GCM 信封；
// 加密密钥来自 WorkBuddy 安装包内置的 at-rest 密钥载荷。
type wbFieldEnvelope struct {
	Suite      int    `json:"suite"`
	KeyID      string `json:"keyId"`
	Nonce      string `json:"nonce"`
	AuthTag    string `json:"authTag"`
	Ciphertext string `json:"ciphertext"`
}

type workBuddyAtRestPayload struct {
	Version         int    `json:"version"`
	AtRestSecretKey string `json:"atRestSecretKey"`
}

var (
	workBuddyKeyMu    sync.Mutex
	workBuddyKey      []byte
	workBuddyKeyID    string
	workBuddyKeyErr   error
	workBuddyKeyErrAt time.Time
	workBuddyKeyUsed  bool

	// 供测试替换。
	workBuddyPayloadFetcher = fetchWorkBuddyBuildPayload
	workBuddyExecFinder     = findWorkBuddyExecutable
)

// decryptWorkBuddyField 解密 workbuddy-desktop.info 中的字段信封。
func decryptWorkBuddyField(envelopeB64 string) (string, error) {
	rawEnv, err := base64.StdEncoding.DecodeString(strings.TrimSpace(envelopeB64))
	if err != nil {
		return "", errors.New("加密字段格式无效")
	}
	var env wbFieldEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return "", errors.New("加密字段格式无效")
	}
	if env.Suite != 1 || env.KeyID == "" {
		return "", errors.New("不支持的加密字段套件")
	}
	key, err := workBuddyAtRestKey(env.KeyID)
	if err != nil {
		return "", err
	}
	plain, err := openWBFieldEnvelope(env, key)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func workBuddyAtRestKey(expectedKeyID string) ([]byte, error) {
	workBuddyKeyMu.Lock()
	defer workBuddyKeyMu.Unlock()
	if workBuddyKeyUsed && workBuddyKeyID == expectedKeyID && len(workBuddyKey) == 32 {
		return append([]byte(nil), workBuddyKey...), nil
	}
	if workBuddyKeyUsed && workBuddyKeyErr != nil && time.Since(workBuddyKeyErrAt) < 10*time.Minute {
		return nil, workBuddyKeyErr
	}
	payloadRaw, err := workBuddyPayloadFetcher()
	if err != nil {
		workBuddyKeyUsed = true
		workBuddyKeyID = ""
		workBuddyKeyErr = err
		workBuddyKeyErrAt = time.Now()
		return nil, err
	}
	var payload workBuddyAtRestPayload
	if err := json.Unmarshal(payloadRaw, &payload); err != nil || payload.Version != 1 || payload.AtRestSecretKey == "" {
		err = errors.New("WorkBuddy 密钥载荷无效")
		workBuddyKeyUsed = true
		workBuddyKeyID = ""
		workBuddyKeyErr = err
		workBuddyKeyErrAt = time.Now()
		return nil, err
	}
	rawSecret, err := base64.StdEncoding.DecodeString(payload.AtRestSecretKey)
	if err != nil || len(rawSecret) != 32 {
		err = errors.New("WorkBuddy 密钥载荷无效")
		workBuddyKeyUsed = true
		workBuddyKeyID = ""
		workBuddyKeyErr = err
		workBuddyKeyErrAt = time.Now()
		return nil, err
	}
	derived := sha256.Sum256([]byte(payload.AtRestSecretKey))
	keyID := deriveAtRestKeyID(derived[:])
	workBuddyKey = append([]byte(nil), derived[:]...)
	workBuddyKeyID = keyID
	workBuddyKeyErr = nil
	workBuddyKeyUsed = true
	if keyID != expectedKeyID {
		return nil, fmt.Errorf("WorkBuddy 密钥不匹配（期望 %s，实际 %s）", expectedKeyID, keyID)
	}
	return append([]byte(nil), workBuddyKey...), nil
}

func deriveAtRestKeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:16]
}

func openWBFieldEnvelope(env wbFieldEnvelope, key []byte) ([]byte, error) {
	if env.Suite != 1 {
		return nil, errors.New("不支持的加密字段套件")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != 12 {
		return nil, errors.New("加密字段 nonce 无效")
	}
	tag, err := base64.StdEncoding.DecodeString(env.AuthTag)
	if err != nil || len(tag) != 16 {
		return nil, errors.New("加密字段认证标签无效")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, errors.New("加密字段密文无效")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := make([]byte, 0, len(ciphertext)+len(tag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, tag...)
	plain, err := gcm.Open(nil, nonce, sealed, buildWBAAD(env.KeyID, env.Suite))
	if err != nil {
		return nil, errors.New("WorkBuddy 凭据解密失败")
	}
	return plain, nil
}

// buildWBAAD 复刻 WorkBuddy at-rest 字段模式（sym-v1 + field framing）的 AAD 结构。
func buildWBAAD(keyID string, suite int) []byte {
	var buf bytes.Buffer
	buf.WriteString("WB-AAD\x00")
	buf.WriteByte(1)
	writeLenPrefixed(&buf, "WBEV1")
	writeLenPrefixed(&buf, "sym-v1")
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(suite))
	buf.Write(u32[:])
	writeLenPrefixed(&buf, keyID)
	buf.WriteByte(2) // framing=field
	buf.WriteByte(0) // sequence absent
	buf.WriteByte(0) // final absent
	return buf.Bytes()
}

func writeLenPrefixed(buf *bytes.Buffer, s string) {
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(s)))
	buf.Write(u32[:])
	buf.WriteString(s)
}

// fetchWorkBuddyBuildPayload 从已安装的 WorkBuddy 客户端的原生绑定读取 at-rest 密钥载荷。
// 该载荷仅在需要对 workbuddy-desktop.info 的加密字段做本地解密时惰性获取。
func fetchWorkBuddyBuildPayload() ([]byte, error) {
	exe, err := workBuddyExecFinder()
	if err != nil {
		return nil, err
	}
	script := `try{const s=process._linkedBinding("electron_browser_workbuddy_storage").loggerGet();process.stdout.write(s)}catch(e){process.exit(2)}`
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-e", script)
	cmd.Env = append(os.Environ(), "ELECTRON_RUN_AS_NODE=1", "ELECTRON_NO_ATTACH_CONSOLE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("无法从 WorkBuddy(%s) 获取本地解密密钥: %v", exe, err)
	}
	out := bytes.TrimSpace(stdout.Bytes())
	start := bytes.IndexByte(out, '{')
	end := bytes.LastIndexByte(out, '}')
	if start < 0 || end < start {
		return nil, fmt.Errorf("WorkBuddy(%s) 密钥载荷格式无效", exe)
	}
	return out[start : end+1], nil
}

func findWorkBuddyExecutable() (string, error) {
	if p := strings.TrimSpace(os.Getenv("WORKBUDDY_EXE")); p != "" {
		if isExecutableFile(p) {
			return resolveWorkBuddyRuntimeExecutable(p), nil
		}
	}
	for _, envName := range []string{"WORKBUDDY_INSTALL_DIR", "WORKBUDDY_APP_PATH"} {
		if dir := strings.TrimSpace(os.Getenv(envName)); dir != "" {
			if p := filepath.Join(dir, "WorkBuddy.exe"); isExecutableFile(p) {
				return resolveWorkBuddyRuntimeExecutable(p), nil
			}
		}
	}
	if p := workBuddyExecutableFromRegistry(); p != "" {
		return resolveWorkBuddyRuntimeExecutable(p), nil
	}
	if p := workBuddyExecutableFromProcesses(); p != "" {
		return resolveWorkBuddyRuntimeExecutable(p), nil
	}
	if p := workBuddyExecutableFromAppPaths(); p != "" {
		return resolveWorkBuddyRuntimeExecutable(p), nil
	}
	if p := workBuddyExecutableFromDeepLink(); p != "" {
		return resolveWorkBuddyRuntimeExecutable(p), nil
	}
	local := LocalAppDataDir()
	programFiles := os.Getenv("ProgramFiles")
	programFilesX86 := os.Getenv("ProgramFiles(x86)")
	candidates := []string{
		filepath.Join(local, "Programs", "WorkBuddy", "WorkBuddy.exe"),
		filepath.Join(local, "WorkBuddy", "WorkBuddy.exe"),
		filepath.Join(programFiles, "WorkBuddy", "WorkBuddy.exe"),
		filepath.Join(programFilesX86, "WorkBuddy", "WorkBuddy.exe"),
	}
	for _, p := range candidates {
		if isExecutableFile(p) {
			return resolveWorkBuddyRuntimeExecutable(p), nil
		}
	}
	return "", errors.New("未找到 WorkBuddy 客户端安装路径")
}

// resolveWorkBuddyRuntimeExecutable 处理 WorkBuddy 5.13+ 的版本化目录布局：
// 根目录 WorkBuddy.exe 只是启动器，真正带原生绑定的 Electron 可执行文件位于
// versions\<版本>\WorkBuddy-app.exe。
func resolveWorkBuddyRuntimeExecutable(path string) string {
	if path == "" {
		return path
	}
	lowerBase := strings.ToLower(filepath.Base(path))
	if strings.Contains(lowerBase, "workbuddy-app") {
		return path
	}
	versionsDir := filepath.Join(filepath.Dir(path), "versions")
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return path
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	sort.SliceStable(dirs, func(i, j int) bool {
		return compareVersionNames(dirs[i], dirs[j]) > 0
	})
	for _, version := range dirs {
		for _, name := range []string{"WorkBuddy-app.exe", "WorkBuddy.exe"} {
			candidate := filepath.Join(versionsDir, version, name)
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return path
}

func compareVersionNames(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(as) {
			fmt.Sscanf(as[i], "%d", &av)
		}
		if i < len(bs) {
			fmt.Sscanf(bs[i], "%d", &bv)
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return strings.Compare(a, b)
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func workBuddyExecutableFromRegistry() string {
	roots := []struct {
		root registry.Key
		path string
	}{
		{registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.LOCAL_MACHINE, `Software\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.LOCAL_MACHINE, `Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`},
	}
	for _, item := range roots {
		key, err := registry.OpenKey(item.root, item.path, registry.READ)
		if err != nil {
			continue
		}
		names, err := key.ReadSubKeyNames(-1)
		key.Close()
		if err != nil {
			continue
		}
		for _, name := range names {
			sub, err := registry.OpenKey(item.root, item.path+`\`+name, registry.READ)
			if err != nil {
				continue
			}
			displayName, _, _ := sub.GetStringValue("DisplayName")
			if !strings.Contains(strings.ToLower(displayName), "workbuddy") {
				sub.Close()
				continue
			}
			icon, _, _ := sub.GetStringValue("DisplayIcon")
			installLocation, _, _ := sub.GetStringValue("InstallLocation")
			uninstallString, _, _ := sub.GetStringValue("UninstallString")
			sub.Close()
			for _, candidate := range []string{
				parseExecutablePath(icon),
				workBuddyExeFromInstallDir(installLocation),
				workBuddyExeFromCommand(uninstallString),
			} {
				if candidate != "" && isExecutableFile(candidate) {
					return candidate
				}
			}
		}
	}
	return ""
}

func workBuddyExeFromInstallDir(dir string) string {
	dir = strings.TrimSpace(strings.Trim(dir, `"`))
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "WorkBuddy.exe")
}

// workBuddyExeFromCommand 从 UninstallString / 命令行中提取所在目录下的 WorkBuddy.exe。
func workBuddyExeFromCommand(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	if idx := strings.Index(strings.ToLower(command), "workbuddy.exe"); idx >= 0 {
		end := idx + len("workbuddy.exe")
		start := idx
		for start > 0 && !strings.ContainsRune(`" `, rune(command[start-1])) {
			start--
		}
		p := strings.Trim(command[start:end], `"`)
		if isExecutableFile(p) {
			return p
		}
	}
	exe := parseExecutablePath(command)
	if exe == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "WorkBuddy.exe")
}

// workBuddyExecutableFromProcesses 在 WorkBuddy 正在运行时直接读取其进程映像路径，兼容自定义安装目录。
func workBuddyExecutableFromProcesses() string {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if !strings.EqualFold(name, "WorkBuddy.exe") && !strings.EqualFold(name, "WorkBuddy-app.exe") {
			continue
		}
		handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if err != nil {
			continue
		}
		buf := make([]uint16, 1024)
		size := uint32(len(buf))
		if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size); err == nil {
			p := windows.UTF16ToString(buf[:size])
			windows.CloseHandle(handle)
			if isExecutableFile(p) {
				return p
			}
			continue
		}
		windows.CloseHandle(handle)
	}
	return ""
}

func workBuddyExecutableFromDeepLink() string {
	paths := []string{
		`Software\Classes\workbuddy\shell\open\command`,
		`Software\Classes\WorkBuddy\shell\open\command`,
	}
	roots := []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE}
	for _, root := range roots {
		for _, path := range paths {
			key, err := registry.OpenKey(root, path, registry.READ)
			if err != nil {
				continue
			}
			command, _, _ := key.GetStringValue("")
			key.Close()
			if exe := workBuddyExeFromCommand(command); exe != "" && isExecutableFile(exe) {
				return exe
			}
		}
	}
	return ""
}

func workBuddyExecutableFromAppPaths() string {
	paths := []string{
		`Software\Microsoft\Windows\CurrentVersion\App Paths\WorkBuddy.exe`,
	}
	roots := []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE}
	for _, root := range roots {
		for _, path := range paths {
			key, err := registry.OpenKey(root, path, registry.READ)
			if err != nil {
				continue
			}
			value, _, _ := key.GetStringValue("")
			key.Close()
			exe := parseExecutablePath(value)
			if exe != "" && isExecutableFile(exe) {
				return exe
			}
		}
	}
	return ""
}

func parseExecutablePath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, `"`) {
		if end := strings.Index(raw[1:], `"`); end >= 0 {
			return raw[1 : end+1]
		}
	}
	if idx := strings.Index(raw, ",0"); idx > 0 {
		raw = raw[:idx]
	}
	return strings.Trim(raw, `"`)
}
