package sshtunnel

import (
	"bufio"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

const maxLocalSSHKeyBytes = 64 << 10 // 64 KiB cap for PEM/OpenSSH private keys

var (
	// ErrPassphraseRequired indicates an encrypted SSH private key requires a passphrase.
	ErrPassphraseRequired = errors.New("sshtunnel: private key is encrypted and requires a passphrase")
	// ErrInvalidPassphrase indicates the supplied passphrase failed to decrypt the SSH private key.
	ErrInvalidPassphrase = errors.New("sshtunnel: incorrect passphrase for encrypted private key")
	// ErrPuTTYKeyUnsupported indicates a PuTTY .ppk file was supplied instead of OpenSSH/PEM.
	ErrPuTTYKeyUnsupported = errors.New("sshtunnel: PuTTY .ppk format is not supported directly — please export as OpenSSH key via PuTTYgen")
	// ErrLocalKeyAccessDenied indicates a requested local SSH key path escaped ~/.ssh or is invalid.
	ErrLocalKeyAccessDenied = errors.New("sshtunnel: local SSH key path must reside inside ~/.ssh")
)

// LocalSSHKeyInfo describes metadata of a discovered private key in the user's local ~/.ssh directory.
// Raw private key bytes are NEVER included in this struct.
type LocalSSHKeyInfo struct {
	Name        string `json:"name"`
	DisplayPath string `json:"display_path"`
	KeyType     string `json:"key_type,omitempty"` // e.g. "ED25519", "RSA", "ECDSA"
	Encrypted   bool   `json:"encrypted"`
	Fingerprint string `json:"fingerprint,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
}

// LocalSSHConfigHost describes a Host entry parsed from the user's local ~/.ssh/config.
type LocalSSHConfigHost struct {
	Alias          string `json:"alias"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	IdentityFile   string `json:"identity_file,omitempty"`
	MatchedKeyName string `json:"matched_key_name,omitempty"`
}

// LocalSSHDiscovery summarizes locally available SSH keys and ~/.ssh/config host entries
// on the user's desktop workstation (never exposed in `--mode cloud`).
type LocalSSHDiscovery struct {
	SSHDir      string               `json:"ssh_dir,omitempty"`
	Keys        []LocalSSHKeyInfo    `json:"keys"`
	ConfigHosts []LocalSSHConfigHost `json:"config_hosts"`
}

// NormalizePrivateKeyPEM cleans common copy-paste artifacts (UTF-8 BOM, CRLF, accidental quotes)
// and validates that the payload is not an unsupported PuTTY .ppk file.
func NormalizePrivateKeyPEM(raw string) (string, error) {
	s := strings.TrimPrefix(raw, "\uFEFF")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimSpace(s)
	// Strip matching outer quotes if pasted from JSON/YAML/shell output.
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "PuTTY-User-Key-File-") {
		return "", ErrPuTTYKeyUnsupported
	}
	return s, nil
}

// ParsePrivateKeySigner parses an OpenSSH/PEM private key with clear sentinel errors
// for missing passphrases, wrong passphrases, and PuTTY .ppk files.
func ParsePrivateKeySigner(rawPEM, passphrase string) (ssh.Signer, error) {
	clean, err := NormalizePrivateKeyPEM(rawPEM)
	if err != nil {
		return nil, err
	}
	if clean == "" {
		return nil, errors.New("sshtunnel: empty private key")
	}

	var signer ssh.Signer
	if passphrase != "" {
		signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(clean), []byte(passphrase))
	} else {
		signer, err = ssh.ParsePrivateKey([]byte(clean))
	}
	if err == nil {
		return signer, nil
	}

	var missingPass *ssh.PassphraseMissingError
	if errors.As(err, &missingPass) {
		return nil, ErrPassphraseRequired
	}
	if errors.Is(err, x509.IncorrectPasswordError) {
		return nil, ErrInvalidPassphrase
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "passphrase") && passphrase == "" {
		return nil, ErrPassphraseRequired
	}
	if passphrase != "" && (strings.Contains(low, "incorrect") || strings.Contains(low, "cannot decode encrypted") || strings.Contains(low, "decryption")) {
		return nil, ErrInvalidPassphrase
	}
	return nil, fmt.Errorf("sshtunnel: parse private key: %w", err)
}

func resolveUserSSHDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("sshtunnel: unable to determine user home directory")
	}
	return filepath.Join(home, ".ssh"), nil
}

// DiscoverLocalSSH scans the user's ~/.ssh directory for usable private keys and ~/.ssh/config
// host definitions. It returns metadata ONLY and never exposes private key bytes.
func DiscoverLocalSSH() (*LocalSSHDiscovery, error) {
	sshDir, err := resolveUserSSHDir()
	if err != nil {
		return &LocalSSHDiscovery{Keys: []LocalSSHKeyInfo{}, ConfigHosts: []LocalSSHConfigHost{}}, nil
	}
	return discoverLocalSSHFromDir(sshDir)
}

func discoverLocalSSHFromDir(sshDir string) (*LocalSSHDiscovery, error) {
	res := &LocalSSHDiscovery{
		SSHDir:      sshDir,
		Keys:        []LocalSSHKeyInfo{},
		ConfigHosts: []LocalSSHConfigHost{},
	}

	entries, err := os.ReadDir(sshDir)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, err
	}

	keyByName := make(map[string]LocalSSHKeyInfo)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		// Skip known non-private-key files in ~/.ssh.
		if strings.HasSuffix(lower, ".pub") ||
			lower == "config" ||
			lower == "known_hosts" ||
			lower == "known_hosts.old" ||
			lower == "authorized_keys" ||
			lower == "authorized_keys2" ||
			strings.HasPrefix(lower, ".") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxLocalSSHKeyBytes {
			continue
		}
		fullPath := filepath.Join(sshDir, name)
		data, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			continue
		}
		keyMeta, ok := inspectPrivateKeyBytes(name, fullPath, data, info.Size())
		if !ok {
			continue
		}
		res.Keys = append(res.Keys, keyMeta)
		keyByName[name] = keyMeta
	}

	sort.Slice(res.Keys, func(i, j int) bool {
		// Prioritize standard key names first (id_ed25519, id_rsa, id_ecdsa), then alphabetical.
		pi, pj := sshKeyPriority(res.Keys[i].Name), sshKeyPriority(res.Keys[j].Name)
		if pi != pj {
			return pi < pj
		}
		return res.Keys[i].Name < res.Keys[j].Name
	})

	configPath := filepath.Join(sshDir, "config")
	if cfgHosts, cfgErr := parseSSHConfigFile(configPath, keyByName); cfgErr == nil && len(cfgHosts) > 0 {
		res.ConfigHosts = cfgHosts
	}

	return res, nil
}

func sshKeyPriority(name string) int {
	switch strings.ToLower(name) {
	case "id_ed25519":
		return 0
	case "id_rsa":
		return 1
	case "id_ecdsa":
		return 2
	default:
		return 10
	}
}

func inspectPrivateKeyBytes(name, fullPath string, data []byte, sizeBytes int64) (LocalSSHKeyInfo, bool) {
	clean, err := NormalizePrivateKeyPEM(string(data))
	if err != nil || !strings.Contains(clean, "-----BEGIN ") || !strings.Contains(clean, "PRIVATE KEY-----") {
		return LocalSSHKeyInfo{}, false
	}

	meta := LocalSSHKeyInfo{
		Name:        name,
		DisplayPath: "~/.ssh/" + name,
		SizeBytes:   sizeBytes,
	}

	signer, parseErr := ssh.ParsePrivateKey([]byte(clean))
	if parseErr == nil && signer != nil {
		meta.Encrypted = false
		meta.KeyType = friendlySSHKeyType(signer.PublicKey().Type())
		meta.Fingerprint = ssh.FingerprintSHA256(signer.PublicKey())
		return meta, true
	}

	var missingPass *ssh.PassphraseMissingError
	if errors.As(parseErr, &missingPass) {
		meta.Encrypted = true
		// Check companion .pub file for key algorithm & fingerprint if present.
		if pubBytes, pubErr := os.ReadFile(fullPath + ".pub"); pubErr == nil {
			if pubKey, _, _, _, pkErr := ssh.ParseAuthorizedKey(pubBytes); pkErr == nil && pubKey != nil {
				meta.KeyType = friendlySSHKeyType(pubKey.Type())
				meta.Fingerprint = ssh.FingerprintSHA256(pubKey)
			}
		}
		if meta.KeyType == "" {
			meta.KeyType = inferKeyTypeFromHeader(clean)
		}
		return meta, true
	}

	return LocalSSHKeyInfo{}, false
}

func friendlySSHKeyType(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(low, "ed25519"):
		return "ED25519"
	case strings.Contains(low, "rsa"):
		return "RSA"
	case strings.Contains(low, "ecdsa"):
		return "ECDSA"
	case strings.Contains(low, "dsa"):
		return "DSA"
	default:
		return strings.ToUpper(raw)
	}
}

func inferKeyTypeFromHeader(pemText string) string {
	firstLine := strings.SplitN(pemText, "\n", 2)[0]
	up := strings.ToUpper(firstLine)
	switch {
	case strings.Contains(up, "RSA"):
		return "RSA"
	case strings.Contains(up, "EC "):
		return "ECDSA"
	case strings.Contains(up, "OPENSSH"):
		return "OpenSSH"
	default:
		return "PEM"
	}
}

func parseSSHConfigFile(configPath string, knownKeys map[string]LocalSSHKeyInfo) ([]LocalSSHConfigHost, error) {
	f, err := os.Open(configPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var hosts []LocalSSHConfigHost
	var cur *LocalSSHConfigHost

	flush := func() {
		if cur == nil {
			return
		}
		if cur.Host != "" && ValidateSSHHost(cur.Host) == nil {
			if cur.Port <= 0 || cur.Port > 65535 {
				cur.Port = defaultSSHPort
			}
			if cur.User == "" {
				cur.User = defaultSSHUser
			}
			if cur.IdentityFile != "" {
				base := filepath.Base(strings.ReplaceAll(cur.IdentityFile, "\\", "/"))
				if _, ok := knownKeys[base]; ok {
					cur.MatchedKeyName = base
				}
			}
			hosts = append(hosts, *cur)
		}
		cur = nil
	}

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Strip inline comments unless inside quotes.
		if idx := strings.Index(line, " #"); idx != -1 {
			line = strings.TrimSpace(line[:idx])
		}
		key, val, ok := splitSSHConfigDirective(line)
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "host":
			flush()
			// Skip wildcard/pattern blocks (e.g. `Host *`, `Host *.corp`).
			fields := strings.Fields(val)
			if len(fields) == 0 {
				continue
			}
			alias := fields[0]
			if strings.ContainsAny(alias, "*?!") {
				continue
			}
			cur = &LocalSSHConfigHost{
				Alias: alias,
				Port:  defaultSSHPort,
				User:  defaultSSHUser,
			}
		case "hostname":
			if cur != nil {
				cur.Host = trimQuotes(val)
			}
		case "port":
			if cur != nil {
				if p, pErr := strconv.Atoi(trimQuotes(val)); pErr == nil && p >= 1 && p <= 65535 {
					cur.Port = p
				}
			}
		case "user":
			if cur != nil {
				u := trimQuotes(val)
				if ValidateSSHUser(u) == nil {
					cur.User = u
				}
			}
		case "identityfile":
			if cur != nil && cur.IdentityFile == "" {
				cur.IdentityFile = trimQuotes(val)
			}
		}
	}
	flush()
	return hosts, scanner.Err()
}

func splitSSHConfigDirective(line string) (string, string, bool) {
	// OpenSSH config allows either whitespace or '=' separator.
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' || line[i] == '\t' || line[i] == '=' {
			k := strings.TrimSpace(line[:i])
			v := strings.TrimSpace(strings.TrimLeft(line[i+1:], "= \t"))
			if k != "" && v != "" {
				return k, v, true
			}
			return "", "", false
		}
	}
	return "", "", false
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// ReadLocalSSHKey safely reads a private key file strictly jailed inside the user's ~/.ssh directory.
// Accepts a bare key name (e.g. "id_ed25519"), "~/.ssh/id_ed25519", or an absolute path inside ~/.ssh.
// Strictly blocks path traversal, symlink escapes outside ~/.ssh, oversized files, and non-PEM files.
func ReadLocalSSHKey(keyPathOrName string) (pemText string, keyName string, err error) {
	sshDir, err := resolveUserSSHDir()
	if err != nil {
		return "", "", err
	}
	return readLocalSSHKeyFromDir(sshDir, keyPathOrName)
}

func readLocalSSHKeyFromDir(sshDir, keyPathOrName string) (string, string, error) {
	raw := strings.TrimSpace(keyPathOrName)
	if raw == "" {
		return "", "", fmt.Errorf("%w: empty key path", ErrLocalKeyAccessDenied)
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", "", fmt.Errorf("%w: invalid control character", ErrLocalKeyAccessDenied)
	}
	// Block Windows UNC, device, and extended-length paths BEFORE any filesystem call
	// so EvalSymlinks/Stat can never initiate outbound SMB/NTLM connections.
	if strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, "//") {
		return "", "", fmt.Errorf("%w: network/UNC key path is forbidden", ErrLocalKeyAccessDenied)
	}

	norm := strings.ReplaceAll(raw, "\\", "/")
	var candidate string
	switch {
	case strings.HasPrefix(norm, "~/.ssh/"):
		rel := strings.TrimPrefix(norm, "~/.ssh/")
		candidate = filepath.Join(sshDir, filepath.FromSlash(rel))
	case strings.HasPrefix(norm, "~/"):
		// Only allow paths resolving under ~/.ssh
		home := filepath.Dir(sshDir)
		candidate = filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(norm, "~/")))
	case filepath.IsAbs(raw):
		candidate = filepath.Clean(raw)
	default:
		candidate = filepath.Join(sshDir, filepath.FromSlash(norm))
	}

	absSSHDir, err := filepath.Abs(sshDir)
	if err != nil {
		return "", "", err
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", "", err
	}
	// Lexical jail check BEFORE any OS filesystem access (EvalSymlinks/Stat).
	if lexRel, lexErr := filepath.Rel(absSSHDir, absCandidate); lexErr != nil ||
		lexRel == "." || lexRel == ".." ||
		strings.HasPrefix(lexRel, ".."+string(os.PathSeparator)) ||
		filepath.IsAbs(lexRel) {
		return "", "", fmt.Errorf("%w: %q escapes ~/.ssh", ErrLocalKeyAccessDenied, raw)
	}

	realSSHDir := absSSHDir
	if resolved, rErr := filepath.EvalSymlinks(absSSHDir); rErr == nil {
		realSSHDir = resolved
	}

	// Resolve symlinks on the target file to block symlink jailbreaks.
	realCandidate, err := filepath.EvalSymlinks(absCandidate)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("%w: key file %q not found in ~/.ssh", ErrLocalKeyAccessDenied, filepath.Base(raw))
		}
		return "", "", fmt.Errorf("%w: %v", ErrLocalKeyAccessDenied, err)
	}

	rel, err := filepath.Rel(realSSHDir, realCandidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("%w: %q escapes ~/.ssh", ErrLocalKeyAccessDenied, raw)
	}

	info, err := os.Stat(realCandidate)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("%w: %q is not a regular file", ErrLocalKeyAccessDenied, filepath.Base(realCandidate))
	}
	if info.Size() <= 0 || info.Size() > maxLocalSSHKeyBytes {
		return "", "", fmt.Errorf("%w: key file size %d exceeds 64 KiB limit", ErrLocalKeyAccessDenied, info.Size())
	}

	data, err := os.ReadFile(realCandidate)
	if err != nil {
		return "", "", err
	}
	clean, err := NormalizePrivateKeyPEM(string(data))
	if err != nil {
		return "", "", err
	}
	if !strings.Contains(clean, "-----BEGIN ") || !strings.Contains(clean, "PRIVATE KEY-----") {
		return "", "", fmt.Errorf("%w: %q is not a valid PEM/OpenSSH private key", ErrLocalKeyAccessDenied, filepath.Base(realCandidate))
	}
	return clean, filepath.Base(realCandidate), nil
}
