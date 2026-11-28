// Package sshtunnel provides a pure-Go (CGO_ENABLED=0), cross-platform SSH compute,
// multi-GPU probing, safe workspace management, and direct-tcpip tunneling client.
package sshtunnel

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const (
	defaultSSHPort = 22
	defaultSSHUser = "root"
)

// shellMetaChars contains characters that must never appear in parsed SSH host/user specs.
const shellMetaChars = ";|&$`()<>\\\"'*?!#{}~\t\v\f"

// commandMetaChars contains shell control metacharacters disallowed anywhere in an ssh command string
// (excluding '~', which is validated at token level so `-i ~/.ssh/id_ed25519` works safely).
const commandMetaChars = ";|&$`()<>\\\"'*?!#{}\t\v\f"

var (
	// ErrInvalidSSHCommand indicates a malformed or unsafe SSH connection string.
	ErrInvalidSSHCommand = errors.New("sshtunnel: invalid ssh command")
	// ErrHostAccessDenied indicates a host blocked by SSRF / private-network access policy.
	ErrHostAccessDenied = errors.New("sshtunnel: host access denied")
)

var (
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	ietfProtocolPrefix = netip.MustParsePrefix("192.0.0.0/24")
	reservedV4Prefix   = netip.MustParsePrefix("240.0.0.0/4")
	nat64Prefix        = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalPrefix   = netip.MustParsePrefix("64:ff9b:1::/48")
	ipv4CompatPrefix   = netip.MustParsePrefix("::/96")
	ipv4Broadcast      = netip.MustParseAddr("255.255.255.255")
	awsGCPMetadataV4   = netip.MustParseAddr("169.254.169.254")
	awsECSMetadataV4   = netip.MustParseAddr("169.254.170.2")
	tencentMetadataV4  = netip.MustParseAddr("169.254.0.23")
	aliyunMetadataV4   = netip.MustParseAddr("100.100.100.200")
	ociLegacyMetaV4    = netip.MustParseAddr("192.0.0.192")
	awsMetadataV6      = netip.MustParseAddr("fd00:ec2::254")
)

// ParseSSHCommand parses real-world SSH connection strings provided by GPU cloud/rental
// platforms (AutoDL, Vast.ai, RunPod, Xianyu, lab rigs) into validated host, port, and user.
//
// Supported formats:
//   - ssh -p 34567 root@region-42.seetacloud.com
//   - ssh root@1.2.3.4 -p 2222
//   - ssh -p2222 ubuntu@gpu.example.com
//   - ssh -l ubuntu -p 2222 gpu.example.com
//   - ssh://ubuntu@gpu.example.com:2222
//   - root@1.2.3.4:2222
//   - 1.2.3.4 (defaults to port 22, user "root")
//
// Rejects shell metacharacters, newlines/control bytes, spaces in host/user,
// unknown flags or trailing remote commands, and out-of-range ports.
func ParseSSHCommand(raw string) (host string, port int, user string, err error) {
	if raw == "" {
		return "", 0, "", fmt.Errorf("%w: empty input", ErrInvalidSSHCommand)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < 0x20 || b == 0x7f {
			return "", 0, "", fmt.Errorf("%w: control character or newline is not allowed", ErrInvalidSSHCommand)
		}
	}
	if strings.ContainsAny(raw, commandMetaChars) {
		return "", 0, "", fmt.Errorf("%w: shell metacharacters are not allowed", ErrInvalidSSHCommand)
	}

	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", 0, "", fmt.Errorf("%w: empty input", ErrInvalidSSHCommand)
	}

	// Support ssh://[user@]host[:port] URI syntax.
	if strings.HasPrefix(strings.ToLower(trimmed), "ssh://") {
		if strings.ContainsRune(trimmed, '~') {
			return "", 0, "", fmt.Errorf("%w: shell metacharacters are not allowed", ErrInvalidSSHCommand)
		}
		return parseSSHURI(trimmed)
	}

	tokens := strings.Fields(trimmed)
	if len(tokens) == 0 {
		return "", 0, "", fmt.Errorf("%w: empty input", ErrInvalidSSHCommand)
	}

	idx := 0
	hasSSHPrefix := false
	if strings.EqualFold(tokens[0], "ssh") {
		hasSSHPrefix = true
		idx = 1
	}

	var flagPort int
	var hasFlagPort bool
	var flagUser string
	var target string

	for idx < len(tokens) {
		tok := tokens[idx]
		switch {
		case tok == "-p":
			if idx+1 >= len(tokens) {
				return "", 0, "", fmt.Errorf("%w: -p requires a port value", ErrInvalidSSHCommand)
			}
			p, pErr := parseStrictPort(tokens[idx+1])
			if pErr != nil {
				return "", 0, "", pErr
			}
			if hasFlagPort && flagPort != p {
				return "", 0, "", fmt.Errorf("%w: conflicting -p ports (%d vs %d)", ErrInvalidSSHCommand, flagPort, p)
			}
			flagPort = p
			hasFlagPort = true
			idx += 2

		case strings.HasPrefix(tok, "-p") && len(tok) > 2:
			p, pErr := parseStrictPort(tok[2:])
			if pErr != nil {
				return "", 0, "", pErr
			}
			if hasFlagPort && flagPort != p {
				return "", 0, "", fmt.Errorf("%w: conflicting -p ports (%d vs %d)", ErrInvalidSSHCommand, flagPort, p)
			}
			flagPort = p
			hasFlagPort = true
			idx++

		case tok == "-l":
			if idx+1 >= len(tokens) {
				return "", 0, "", fmt.Errorf("%w: -l requires a username", ErrInvalidSSHCommand)
			}
			u := tokens[idx+1]
			if uErr := ValidateSSHUser(u); uErr != nil {
				return "", 0, "", uErr
			}
			if flagUser != "" && flagUser != u {
				return "", 0, "", fmt.Errorf("%w: conflicting -l users", ErrInvalidSSHCommand)
			}
			flagUser = u
			idx += 2

		case strings.HasPrefix(tok, "-l") && len(tok) > 2:
			u := tok[2:]
			if uErr := ValidateSSHUser(u); uErr != nil {
				return "", 0, "", uErr
			}
			if flagUser != "" && flagUser != u {
				return "", 0, "", fmt.Errorf("%w: conflicting -l users", ErrInvalidSSHCommand)
			}
			flagUser = u
			idx++

		case tok == "-i":
			if idx+1 >= len(tokens) {
				return "", 0, "", fmt.Errorf("%w: -i requires a key path", ErrInvalidSSHCommand)
			}
			// Allow platform copy-paste `-i ~/.ssh/id_ed25519` (key selection happens via dedicated UI/API fields).
			idx += 2

		case strings.HasPrefix(tok, "-i") && len(tok) > 2:
			idx++

		case tok == "-L" || tok == "-R" || tok == "-D":
			if idx+1 >= len(tokens) {
				return "", 0, "", fmt.Errorf("%w: %s requires a forwarding spec", ErrInvalidSSHCommand, tok)
			}
			// Ignore local/remote/dynamic port-forwarding flags pasted from Vast/RunPod/lab commands.
			idx += 2

		case (strings.HasPrefix(tok, "-L") || strings.HasPrefix(tok, "-R") || strings.HasPrefix(tok, "-D")) && len(tok) > 2:
			idx++

		case tok == "-o" || (strings.HasPrefix(tok, "-o") && len(tok) > 2):
			var optSpec string
			if tok == "-o" {
				if idx+1 >= len(tokens) {
					return "", 0, "", fmt.Errorf("%w: -o requires an option value", ErrInvalidSSHCommand)
				}
				optSpec = tokens[idx+1]
				idx += 2
			} else {
				optSpec = tok[2:]
				idx++
			}
			if err := validateIgnoredSSHOption(optSpec); err != nil {
				return "", 0, "", err
			}

		case tok == "-J" || strings.HasPrefix(tok, "-J"):
			return "", 0, "", fmt.Errorf("%w: ProxyJump (-J) is not supported yet; connect directly or via VPN/port-forward", ErrInvalidSSHCommand)

		case isIgnoredBoolSSHFlag(tok):
			idx++

		case strings.HasPrefix(tok, "-"):
			return "", 0, "", fmt.Errorf("%w: unsupported ssh flag", ErrInvalidSSHCommand)

		default:
			if strings.ContainsRune(tok, '~') {
				return "", 0, "", fmt.Errorf("%w: shell metacharacters are not allowed", ErrInvalidSSHCommand)
			}
			if target != "" {
				return "", 0, "", fmt.Errorf("%w: unexpected extra command argument", ErrInvalidSSHCommand)
			}
			target = tok
			idx++
		}
	}

	if target == "" {
		if hasSSHPrefix {
			return "", 0, "", fmt.Errorf("%w: missing destination host", ErrInvalidSSHCommand)
		}
		return "", 0, "", fmt.Errorf("%w: missing host", ErrInvalidSSHCommand)
	}

	parsedUser, parsedHost, inlinePort, hasInlinePort, err := parseTargetSpec(target)
	if err != nil {
		return "", 0, "", err
	}

	if flagUser != "" && parsedUser != "" && flagUser != parsedUser {
		return "", 0, "", fmt.Errorf("%w: conflicting usernames %q and %q", ErrInvalidSSHCommand, flagUser, parsedUser)
	}
	user = parsedUser
	if user == "" {
		user = flagUser
	}
	if user == "" {
		user = defaultSSHUser
	}

	if hasFlagPort && hasInlinePort && flagPort != inlinePort {
		return "", 0, "", fmt.Errorf("%w: conflicting ports %d and %d", ErrInvalidSSHCommand, flagPort, inlinePort)
	}
	switch {
	case hasFlagPort:
		port = flagPort
	case hasInlinePort:
		port = inlinePort
	default:
		port = defaultSSHPort
	}

	if err := ValidateSSHUser(user); err != nil {
		return "", 0, "", err
	}
	if err := ValidateSSHHost(parsedHost); err != nil {
		return "", 0, "", err
	}

	return parsedHost, port, user, nil
}

func parseSSHURI(raw string) (host string, port int, user string, err error) {
	if strings.Contains(raw, " ") {
		return "", 0, "", fmt.Errorf("%w: spaces are not allowed in ssh URI", ErrInvalidSSHCommand)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", 0, "", fmt.Errorf("%w: %v", ErrInvalidSSHCommand, err)
	}
	if u.Path != "" && u.Path != "/" {
		return "", 0, "", fmt.Errorf("%w: ssh URI must not contain a path", ErrInvalidSSHCommand)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", 0, "", fmt.Errorf("%w: ssh URI must not contain query or fragment", ErrInvalidSSHCommand)
	}
	if u.User != nil {
		if _, hasPw := u.User.Password(); hasPw {
			return "", 0, "", fmt.Errorf("%w: embedded password in ssh URI is not allowed", ErrInvalidSSHCommand)
		}
		user = u.User.Username()
	}
	if user == "" {
		user = defaultSSHUser
	}
	host = u.Hostname()
	port = defaultSSHPort
	if pStr := u.Port(); pStr != "" {
		p, pErr := parseStrictPort(pStr)
		if pErr != nil {
			return "", 0, "", pErr
		}
		port = p
	}
	if err := ValidateSSHUser(user); err != nil {
		return "", 0, "", err
	}
	if err := ValidateSSHHost(host); err != nil {
		return "", 0, "", err
	}
	return host, port, user, nil
}

func parseTargetSpec(target string) (user, host string, port int, hasPort bool, err error) {
	if strings.Contains(target, "/") {
		return "", "", 0, false, fmt.Errorf("%w: invalid '/' in target", ErrInvalidSSHCommand)
	}
	hostPort := target
	if atCount := strings.Count(target, "@"); atCount > 1 {
		return "", "", 0, false, fmt.Errorf("%w: multiple '@' in target", ErrInvalidSSHCommand)
	} else if atCount == 1 {
		parts := strings.SplitN(target, "@", 2)
		if parts[0] == "" || parts[1] == "" {
			return "", "", 0, false, fmt.Errorf("%w: empty user or host around '@'", ErrInvalidSSHCommand)
		}
		user = parts[0]
		hostPort = parts[1]
	}

	// Bracketed IPv6: [2001:db8::1] or [2001:db8::1]:2222
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.Index(hostPort, "]")
		if closeIdx == -1 {
			return "", "", 0, false, fmt.Errorf("%w: unclosed IPv6 bracket", ErrInvalidSSHCommand)
		}
		inner := hostPort[1:closeIdx]
		if _, ipErr := netip.ParseAddr(inner); ipErr != nil {
			return "", "", 0, false, fmt.Errorf("%w: invalid IPv6 host %q", ErrInvalidSSHCommand, inner)
		}
		rest := hostPort[closeIdx+1:]
		if rest == "" {
			return user, inner, 0, false, nil
		}
		if !strings.HasPrefix(rest, ":") {
			return "", "", 0, false, fmt.Errorf("%w: invalid trailing characters after IPv6 host", ErrInvalidSSHCommand)
		}
		p, pErr := parseStrictPort(rest[1:])
		if pErr != nil {
			return "", "", 0, false, pErr
		}
		return user, inner, p, true, nil
	}

	if strings.ContainsAny(hostPort, "[]") {
		return "", "", 0, false, fmt.Errorf("%w: unexpected bracket in host", ErrInvalidSSHCommand)
	}

	// Bare IPv6 address (contains multiple colons)
	if strings.Count(hostPort, ":") > 1 {
		if _, ipErr := netip.ParseAddr(hostPort); ipErr != nil {
			return "", "", 0, false, fmt.Errorf("%w: invalid host %q", ErrInvalidSSHCommand, hostPort)
		}
		return user, hostPort, 0, false, nil
	}

	// host:port
	if colonIdx := strings.IndexByte(hostPort, ':'); colonIdx != -1 {
		h := hostPort[:colonIdx]
		pStr := hostPort[colonIdx+1:]
		if h == "" || pStr == "" {
			return "", "", 0, false, fmt.Errorf("%w: empty host or port in %q", ErrInvalidSSHCommand, hostPort)
		}
		p, pErr := parseStrictPort(pStr)
		if pErr != nil {
			return "", "", 0, false, pErr
		}
		return user, h, p, true, nil
	}

	return user, hostPort, 0, false, nil
}

func parseStrictPort(s string) (int, error) {
	if s == "" || len(s) > 5 {
		return 0, fmt.Errorf("%w: invalid port (must be numeric 1..65535)", ErrInvalidSSHCommand)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("%w: invalid port (must be numeric 1..65535)", ErrInvalidSSHCommand)
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p <= 0 || p > 65535 {
		return 0, fmt.Errorf("%w: port out of valid range 1..65535", ErrInvalidSSHCommand)
	}
	return p, nil
}

func isIgnoredBoolSSHFlag(tok string) bool {
	if !strings.HasPrefix(tok, "-") || len(tok) < 2 {
		return false
	}
	for i := 1; i < len(tok); i++ {
		switch tok[i] {
		case 'N', 'C', 'g', 'T', 't', 'q', 'v', '4', '6', 'f', 'A', 'X', 'Y', 'n':
		default:
			return false
		}
	}
	return true
}

func validateIgnoredSSHOption(spec string) error {
	eqIdx := strings.IndexByte(spec, '=')
	if eqIdx <= 0 || eqIdx == len(spec)-1 {
		return fmt.Errorf("%w: invalid -o option format", ErrInvalidSSHCommand)
	}
	key := strings.ToLower(strings.TrimSpace(spec[:eqIdx]))
	switch key {
	case "proxycommand", "localcommand", "permitlocalcommand", "remotecommand":
		return fmt.Errorf("%w: unsafe ssh -o option is not allowed", ErrInvalidSSHCommand)
	case "proxyjump":
		return fmt.Errorf("%w: ProxyJump is not supported yet; connect directly or via VPN/port-forward", ErrInvalidSSHCommand)
	case "stricthostkeychecking",
		"userknownhostsfile",
		"serveraliveinterval",
		"serveralivecountmax",
		"connecttimeout",
		"identitiesonly",
		"pubkeyauthentication",
		"preferredauthentications",
		"tcpkeepalive",
		"batchmode",
		"loglevel",
		"compression",
		"forwardagent",
		"addkeystoagent",
		"pubkeyacceptedalgorithms",
		"hostkeyalgorithms":
		return nil
	default:
		return fmt.Errorf("%w: unsupported ssh -o option", ErrInvalidSSHCommand)
	}
}

// ValidateSSHUser checks that user is a safe POSIX login username.
func ValidateSSHUser(user string) error {
	if user == "" || len(user) > 64 {
		return fmt.Errorf("%w: invalid username length", ErrInvalidSSHCommand)
	}
	for i := 0; i < len(user); i++ {
		c := user[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha && !isDigit && c != '_' {
				return fmt.Errorf("%w: username %q has invalid leading character", ErrInvalidSSHCommand, user)
			}
			continue
		}
		if !isAlpha && !isDigit && c != '_' && c != '-' && c != '.' {
			return fmt.Errorf("%w: username %q contains invalid character", ErrInvalidSSHCommand, user)
		}
	}
	return nil
}

// ValidateSSHHost checks that host is a valid IP address or DNS hostname without unsafe characters.
func ValidateSSHHost(host string) error {
	if host == "" || len(host) > 253 {
		return fmt.Errorf("%w: invalid host length", ErrInvalidSSHCommand)
	}
	if strings.ContainsAny(host, " \t\r\n%/"+shellMetaChars) {
		return fmt.Errorf("%w: host %q contains illegal characters", ErrInvalidSSHCommand, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return fmt.Errorf("%w: IPv6 zone identifier not allowed in host", ErrInvalidSSHCommand)
		}
		return nil
	}

	// Reject IPv4/IPv6 obfuscations (e.g. "2130706433", "0x7f000001", "0177.0.0.1", "127.1").
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("%w: invalid hostname %q", ErrInvalidSSHCommand, host)
	}
	labels := strings.Split(trimmed, ".")
	allNumeric := true
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return fmt.Errorf("%w: invalid hostname label in %q", ErrInvalidSSHCommand, host)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("%w: hostname label cannot start or end with '-'", ErrInvalidSSHCommand)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
			if !ok {
				return fmt.Errorf("%w: invalid character in hostname %q", ErrInvalidSSHCommand, host)
			}
		}
		if !looksNumericLiteral(label) {
			allNumeric = false
		}
	}
	if allNumeric {
		return fmt.Errorf("%w: obfuscated numeric host %q is not allowed", ErrInvalidSSHCommand, host)
	}
	return nil
}

func looksNumericLiteral(label string) bool {
	if label == "" {
		return false
	}
	low := strings.ToLower(label)
	if strings.HasPrefix(low, "0x") && len(low) > 2 {
		for i := 2; i < len(low); i++ {
			c := low[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(low); i++ {
		if low[i] < '0' || low[i] > '9' {
			return false
		}
	}
	return true
}

// ValidateHostAccess enforces SSRF protections on SSH target hosts.
//
// When allowPrivateLAN is false, it blocks loopback, link-local (including cloud IMDS
// 169.254.169.254 and fe80::/10), RFC1918/ULA private addresses, CGNAT (100.64.0.0/10),
// localhost/mDNS/cloud-metadata hostnames, and unspecified/multicast/broadcast addresses.
//
// When allowPrivateLAN is true (for home Linux GPU rigs and lab LAN servers), private LAN
// and loopback addresses are permitted while unspecified, multicast, broadcast, and cloud
// metadata IMDS endpoints remain blocked.
func ValidateHostAccess(host string, allowPrivateLAN bool) error {
	clean := strings.TrimSpace(host)
	if clean != host || clean == "" {
		return fmt.Errorf("%w: invalid host %q", ErrHostAccessDenied, host)
	}
	if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
		clean = clean[1 : len(clean)-1]
	}
	if err := ValidateSSHHost(clean); err != nil {
		return fmt.Errorf("%w: %v", ErrHostAccessDenied, err)
	}

	if addr, err := netip.ParseAddr(clean); err == nil {
		return validateAddrAccess(addr, allowPrivateLAN)
	}

	// Hostname checks (normalize trailing DNS root dot).
	lower := strings.ToLower(strings.TrimSuffix(clean, "."))

	// Always block cloud metadata hostnames even in LAN mode.
	if isCloudMetadataHost(lower) {
		return fmt.Errorf("%w: cloud metadata host %q is blocked", ErrHostAccessDenied, host)
	}

	if !allowPrivateLAN {
		if isLocalHostname(lower) {
			return fmt.Errorf("%w: local/loopback host %q is blocked (enable private LAN access to allow)", ErrHostAccessDenied, host)
		}
	}

	return nil
}

func validateAddrAccess(raw netip.Addr, allowPrivateLAN bool) error {
	addr := raw.Unmap()
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrHostAccessDenied)
	}
	if addr.IsUnspecified() {
		return fmt.Errorf("%w: unspecified address %s is blocked", ErrHostAccessDenied, addr)
	}
	if addr.IsMulticast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() {
		return fmt.Errorf("%w: multicast address %s is blocked", ErrHostAccessDenied, addr)
	}
	if addr == ipv4Broadcast {
		return fmt.Errorf("%w: broadcast address %s is blocked", ErrHostAccessDenied, addr)
	}
	if addr == awsGCPMetadataV4 ||
		addr == awsECSMetadataV4 ||
		addr == tencentMetadataV4 ||
		addr == aliyunMetadataV4 ||
		addr == ociLegacyMetaV4 ||
		addr == awsMetadataV6 {
		return fmt.Errorf("%w: cloud metadata address %s is blocked", ErrHostAccessDenied, addr)
	}

	if !allowPrivateLAN {
		if addr.IsLoopback() {
			return fmt.Errorf("%w: loopback address %s is blocked", ErrHostAccessDenied, addr)
		}
		if addr.IsLinkLocalUnicast() {
			return fmt.Errorf("%w: link-local address %s is blocked", ErrHostAccessDenied, addr)
		}
		if addr.IsPrivate() {
			return fmt.Errorf("%w: private LAN address %s is blocked", ErrHostAccessDenied, addr)
		}
		if cgnatPrefix.Contains(addr) ||
			benchmarkPrefix.Contains(addr) ||
			ietfProtocolPrefix.Contains(addr) ||
			reservedV4Prefix.Contains(addr) ||
			nat64Prefix.Contains(addr) ||
			nat64LocalPrefix.Contains(addr) ||
			(addr.Is6() && ipv4CompatPrefix.Contains(addr)) {
			return fmt.Errorf("%w: reserved non-public address %s is blocked", ErrHostAccessDenied, addr)
		}
		// Block IPv4 "this network" 0.0.0.0/8 (e.g. 0.1.2.3).
		if addr.Is4() && addr.As4()[0] == 0 {
			return fmt.Errorf("%w: reserved 0.0.0.0/8 address %s is blocked", ErrHostAccessDenied, addr)
		}
	}
	return nil
}

func isCloudMetadataHost(lower string) bool {
	switch lower {
	case "metadata",
		"metadata.google.internal",
		"metadata.goog",
		"metadata.azure.internal",
		"metadata.tencentyun.com",
		"instance-data",
		"instance-data.ec2.internal":
		return true
	}
	return strings.HasSuffix(lower, ".metadata.google.internal")
}

func isLocalHostname(lower string) bool {
	switch lower {
	case "localhost", "localhost.localdomain", "ip6-localhost", "ip6-loopback", "local":
		return true
	}
	return strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".local") ||
		strings.HasSuffix(lower, ".localdomain") ||
		strings.HasSuffix(lower, ".home.arpa") ||
		strings.HasSuffix(lower, ".internal")
}

// joinHostPort formats host and port into a valid network dial address.
func joinHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}
