package sshtunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
)

// --- In-process pure-Go mock SSH server ---

type mockSSHServer struct {
	t           *testing.T
	listener    net.Listener
	hostSigner  ssh.Signer
	hostFP      string
	password    string
	allowedPub  ssh.PublicKey
	execHandler func(cmd string, stdin []byte) (stdout []byte, stderr []byte, exitCode int)

	mu            sync.Mutex
	files         map[string][]byte
	dirs          map[string]bool
	activeConns   map[net.Conn]struct{}
	keepaliveHits atomic.Int32
	closed        bool
}

func newMockSSHServer(t *testing.T, password string, allowedPub ssh.PublicKey) *mockSSHServer {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new host signer: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ssh: %v", err)
	}

	s := &mockSSHServer{
		t:           t,
		listener:    ln,
		hostSigner:  signer,
		hostFP:      ssh.FingerprintSHA256(signer.PublicKey()),
		password:    password,
		allowedPub:  allowedPub,
		files:       make(map[string][]byte),
		dirs:        map[string]bool{"/": true, "/tmp": true, "/root": true},
		activeConns: make(map[net.Conn]struct{}),
	}
	go s.serve()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *mockSSHServer) addr() (string, int) {
	tcpAddr := s.listener.Addr().(*net.TCPAddr)
	return tcpAddr.IP.String(), tcpAddr.Port
}

func (s *mockSSHServer) rotateHostKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("rotate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new rotated signer: %v", err)
	}
	s.mu.Lock()
	s.hostSigner = signer
	s.hostFP = ssh.FingerprintSHA256(signer.PublicKey())
	fp := s.hostFP
	s.mu.Unlock()
	return fp
}

func (s *mockSSHServer) dropAllConnections() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.activeConns))
	for c := range s.activeConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *mockSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.listener.Close()
	s.dropAllConnections()
}

func (s *mockSSHServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.activeConns[conn] = struct{}{}
		hostSigner := s.hostSigner
		s.mu.Unlock()

		go s.handleConn(conn, hostSigner)
	}
}

func (s *mockSSHServer) handleConn(rawConn net.Conn, hostSigner ssh.Signer) {
	defer func() {
		s.mu.Lock()
		delete(s.activeConns, rawConn)
		s.mu.Unlock()
		_ = rawConn.Close()
	}()

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if s.password != "" && string(pass) == s.password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.allowedPub != nil && bytes.Equal(key.Marshal(), s.allowedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sshConn.Close() }()

	go func() {
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				s.keepaliveHits.Add(1)
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for newChan := range chans {
		switch newChan.ChannelType() {
		case "session":
			go s.handleSession(newChan)
		case "direct-tcpip":
			go s.handleDirectTCPIP(newChan)
		default:
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
		}
	}
}

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (s *mockSSHServer) handleDirectTCPIP(newChan ssh.NewChannel) {
	var payload directTCPIPPayload
	if err := ssh.Unmarshal(newChan.ExtraData(), &payload); err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
		return
	}
	targetAddr := net.JoinHostPort(payload.DestAddr, strconv.Itoa(int(payload.DestPort)))
	upstream, err := net.DialTimeout("tcp", targetAddr, 5*time.Second)
	if err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := newChan.Accept()
	if err != nil {
		_ = upstream.Close()
		return
	}
	go ssh.DiscardRequests(reqs)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, ch)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, upstream)
		_ = ch.CloseWrite()
	}()
	wg.Wait()
	_ = upstream.Close()
	_ = ch.Close()
}

type execPayload struct {
	Command string
}

type exitStatusPayload struct {
	Status uint32
}

func (s *mockSSHServer) handleSession(newChan ssh.NewChannel) {
	ch, reqs, err := newChan.Accept()
	if err != nil {
		return
	}
	defer func() { _ = ch.Close() }()

	for req := range reqs {
		switch req.Type {
		case "exec":
			var p execPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

			go func(command string) {
				stdinData, _ := io.ReadAll(ch)
				var stdout, stderr []byte
				var exitCode int

				if s.execHandler != nil {
					stdout, stderr, exitCode = s.execHandler(command, stdinData)
				} else {
					stdout, stderr, exitCode = s.defaultExec(command, stdinData)
				}

				if len(stdout) > 0 {
					_, _ = ch.Write(stdout)
				}
				if len(stderr) > 0 {
					_, _ = ch.Stderr().Write(stderr)
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&exitStatusPayload{Status: uint32(exitCode)}))
				_ = ch.Close()
			}(p.Command)

		case "signal":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			_ = ch.Close()
			return

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *mockSSHServer) defaultExec(cmd string, stdin []byte) ([]byte, []byte, int) {
	// Unwrap optional `/bin/sh -c '<quoted>'` wrapper used by ExecStream for fish/tcsh compatibility.
	rest := strings.TrimSpace(cmd)
	if strings.HasPrefix(rest, "/bin/sh -c ") {
		rest = strings.TrimSpace(unquotePOSIXSingle(strings.TrimSpace(rest[len("/bin/sh -c "):])))
	}
	// Parse optional `export K='V' ...; ` prefix.
	env := map[string]string{}
	if strings.HasPrefix(rest, "export ") {
		if semi := findUnquotedSemicolon(rest); semi != -1 {
			exportPart := strings.TrimSpace(rest[len("export "):semi])
			for _, assign := range splitShellAssignments(exportPart) {
				k, v, ok := strings.Cut(assign, "=")
				if ok {
					env[k] = unquotePOSIXSingle(v)
				}
			}
			rest = strings.TrimSpace(rest[semi+1:])
		}
	}

	// Probe script
	if strings.Contains(rest, "===HOST===") && strings.Contains(rest, "nvidia-smi") {
		out := strings.Join([]string{
			"===HOST===",
			"autodl-a100-node01",
			"===OS===",
			"Ubuntu 22.04.4 LTS",
			"===DISK===",
			"524288000", // 500 GB in 1K blocks
			"===TOOLS===",
			"python3=1",
			"docker=1",
			"ollama=1",
			"nvidia-smi=1",
			"===GPU===",
			"0, NVIDIA A100-SXM4-80GB, 81920, 62000, 92, 68",
			"1, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 32",
			"2, NVIDIA A100-SXM4-80GB, 81920, 120, [N/A], [Not Supported]",
		}, "\n") + "\n"
		return []byte(out), nil, 0
	}

	// UploadBytes: `[mkdir -p -- 'dir' && ]cat > 'tmp' && mv -f -- 'tmp' 'dst'` or legacy `cat > 'dst'`
	if idx := strings.Index(rest, "cat > "); idx != -1 {
		afterCat := strings.TrimSpace(rest[idx+len("cat > "):])
		target := ""
		if mvIdx := strings.Index(afterCat, "&& mv -f -- "); mvIdx != -1 {
			mvPart := strings.TrimSpace(afterCat[mvIdx+len("&& mv -f -- "):])
			if orIdx := strings.Index(mvPart, " || "); orIdx != -1 {
				mvPart = strings.TrimSpace(mvPart[:orIdx])
			}
			args := splitShellAssignments(mvPart)
			if len(args) >= 2 {
				target = unquotePOSIXSingle(args[1])
			}
		}
		if target == "" {
			target = unquotePOSIXSingle(afterCat)
		}
		s.mu.Lock()
		s.ensureDirsLocked(path.Dir(target))
		cp := append([]byte(nil), stdin...)
		s.files[path.Clean(target)] = cp
		s.mu.Unlock()
		return nil, nil, 0
	}

	// DownloadBytes: `cat -- 'path'`
	if strings.HasPrefix(rest, "cat -- ") {
		target := path.Clean(unquotePOSIXSingle(strings.TrimSpace(rest[len("cat -- "):])))
		s.mu.Lock()
		data, ok := s.files[target]
		s.mu.Unlock()
		if !ok {
			return nil, []byte("cat: no such file"), 1
		}
		return data, nil, 0
	}

	// ListDir
	if strings.Contains(rest, "find ") && strings.Contains(rest, "-printf") {
		if start := strings.Index(rest, "find "); start != -1 {
			after := rest[start+len("find "):]
			end := strings.Index(after, " -maxdepth")
			if end != -1 {
				dir := path.Clean(unquotePOSIXSingle(strings.TrimSpace(after[:end])))
				s.mu.Lock()
				defer s.mu.Unlock()
				if !s.dirs[dir] {
					return nil, []byte("directory not found\n"), 1
				}
				var out strings.Builder
				seenSub := map[string]bool{}
				for fPath, content := range s.files {
					if path.Dir(fPath) == dir {
						fmt.Fprintf(&out, "f\t%d\t1730000000.0\t%s\n", len(content), path.Base(fPath))
					}
				}
				for dPath := range s.dirs {
					if dPath != dir && path.Dir(dPath) == dir && !seenSub[dPath] {
						seenSub[dPath] = true
						fmt.Fprintf(&out, "d\t4096\t1730000000.0\t%s\n", path.Base(dPath))
					}
				}
				return []byte(out.String()), nil, 0
			}
		}
	}

	// WipeWorkspace / DeletePath: `...rm -rf --one-file-system -- 'path'` or `...rm -rf -- 'path'`
	for _, rmPrefix := range []string{"rm -rf --one-file-system -- ", "rm -rf -- "} {
		if idx := strings.LastIndex(rest, rmPrefix); idx != -1 {
			target := path.Clean(unquotePOSIXSingle(strings.TrimSpace(rest[idx+len(rmPrefix):])))
			s.mu.Lock()
			delete(s.files, target)
			delete(s.dirs, target)
			prefix := target + "/"
			for k := range s.files {
				if strings.HasPrefix(k, prefix) {
					delete(s.files, k)
				}
			}
			for k := range s.dirs {
				if strings.HasPrefix(k, prefix) {
					delete(s.dirs, k)
				}
			}
			s.mu.Unlock()
			return nil, nil, 0
		}
	}

	// ExecDetached
	if strings.Contains(rest, "nohup sh -c ") && strings.HasSuffix(rest, "& echo $!") {
		return []byte("42424\n"), nil, 0
	}

	// Env inspection helper for tests
	if rest == "print-env-cuda" {
		return []byte(env["CUDA_VISIBLE_DEVICES"] + "|" + env["EXTRA_VAL"]), nil, 0
	}

	if rest == "exit-42" {
		return []byte("partial-out"), []byte("boom-err"), 42
	}

	return []byte("ok:" + rest), nil, 0
}

func (s *mockSSHServer) ensureDirsLocked(dir string) {
	cur := path.Clean(dir)
	for cur != "." && cur != "/" {
		s.dirs[cur] = true
		parent := path.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	s.dirs["/"] = true
}

func findUnquotedSemicolon(s string) int {
	inSingle := false
	for i := 0; i < len(s); i++ {
		if !inSingle && s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '\'' {
			inSingle = !inSingle
		} else if s[i] == ';' && !inSingle {
			return i
		}
	}
	return -1
}

func splitShellAssignments(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inSingle && c == '\\' && i+1 < len(s) {
			cur.WriteByte(c)
			i++
			cur.WriteByte(s[i])
			continue
		}
		if c == '\'' {
			inSingle = !inSingle
			cur.WriteByte(c)
		} else if c == ' ' && !inSingle {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		} else {
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func unquotePOSIXSingle(s string) string {
	s = strings.TrimSpace(s)
	var out strings.Builder
	inSingle := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inSingle && c == '\\' && i+1 < len(s) {
			i++
			out.WriteByte(s[i])
			continue
		}
		if c == '\'' {
			inSingle = !inSingle
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

func generateTestClientKey(t *testing.T, passphrase string) (pemStr string, pub ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new client signer: %v", err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test-client", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "test-client")
	}
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	return string(pem.EncodeToMemory(block)), signer.PublicKey()
}

// --- Unit & Integration Tests ---

func TestParseSSHCommand(t *testing.T) {
	validCases := []struct {
		raw      string
		wantHost string
		wantPort int
		wantUser string
	}{
		{
			raw:      "ssh -p 34567 root@region-42.seetacloud.com",
			wantHost: "region-42.seetacloud.com",
			wantPort: 34567,
			wantUser: "root",
		},
		{
			raw:      "ssh root@1.2.3.4 -p 2222",
			wantHost: "1.2.3.4",
			wantPort: 2222,
			wantUser: "root",
		},
		{
			raw:      "ssh -p2222 ubuntu@gpu.example.com",
			wantHost: "gpu.example.com",
			wantPort: 2222,
			wantUser: "ubuntu",
		},
		{
			raw:      "root@1.2.3.4:2222",
			wantHost: "1.2.3.4",
			wantPort: 2222,
			wantUser: "root",
		},
		{
			raw:      "1.2.3.4",
			wantHost: "1.2.3.4",
			wantPort: 22,
			wantUser: "root",
		},
		{
			raw:      "ssh -l trainer -p 2022 gpu-01.lab.org",
			wantHost: "gpu-01.lab.org",
			wantPort: 2022,
			wantUser: "trainer",
		},
		{
			raw:      "ssh://ubuntu@gpu.example.com:22022",
			wantHost: "gpu.example.com",
			wantPort: 22022,
			wantUser: "ubuntu",
		},
		{
			raw:      "ubuntu@[2001:db8::1]:2222",
			wantHost: "2001:db8::1",
			wantPort: 2222,
			wantUser: "ubuntu",
		},
		{
			raw:      "  ssh -p 34567   root@region-42.seetacloud.com  ",
			wantHost: "region-42.seetacloud.com",
			wantPort: 34567,
			wantUser: "root",
		},
	}

	for _, tc := range validCases {
		host, port, user, err := ParseSSHCommand(tc.raw)
		if err != nil {
			t.Errorf("ParseSSHCommand(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if host != tc.wantHost || port != tc.wantPort || user != tc.wantUser {
			t.Errorf("ParseSSHCommand(%q) = (%q, %d, %q), want (%q, %d, %q)",
				tc.raw, host, port, user, tc.wantHost, tc.wantPort, tc.wantUser)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"ssh",
		"ssh -p 0 root@1.2.3.4",
		"ssh -p 65536 root@1.2.3.4",
		"ssh -p -22 root@1.2.3.4",
		"ssh -p abc root@1.2.3.4",
		"root@1.2.3.4:0",
		"root@1.2.3.4:70000",
		"ssh -p 2222 root@1.2.3.4:3333", // conflicting ports
		"ssh root@1.2.3.4; id",
		"ssh root@1.2.3.4 && whoami",
		"ssh root@1.2.3.4 | cat /etc/passwd",
		"ssh root@$(whoami).example.com",
		"ssh root@`id`.example.com",
		"ssh root@1.2.3.4\nwhoami",
		"ssh root@1.2.3.4\rwhoami",
		"ssh root@1.2.3.4\x00",
		"my user@1.2.3.4",
		"root@bad host.com",
		"ssh root@1.2.3.4 rm -rf /",
		"ssh -o ProxyCommand=sh root@1.2.3.4",
		"ssh://root:secret@1.2.3.4:22",
		"-baduser@1.2.3.4",
		"root@-badhost",
		"root@2130706433",
		"root@0x7f000001",
		"root@0177.0.0.1",
	}

	for _, raw := range invalidCases {
		host, port, user, err := ParseSSHCommand(raw)
		if err == nil {
			t.Errorf("ParseSSHCommand(%q) succeeded with (%q, %d, %q), expected error", raw, host, port, user)
		}
	}
}

func TestValidateHostAccess(t *testing.T) {
	// Blocked when allowPrivateLAN == false
	blockedPublicMode := []string{
		"127.0.0.1",
		"127.0.0.2",
		"::1",
		"::ffff:127.0.0.1",
		"localhost",
		"localhost.",
		"sub.localhost",
		"mybox.local",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"169.254.1.10",
		"fe80::1",
		"10.0.0.5",
		"172.16.0.10",
		"192.168.1.50",
		"100.64.0.1",
		"fc00::1",
		"0.0.0.0",
		"::",
		"224.0.0.1",
		"255.255.255.255",
		"metadata.google.internal",
		"metadata",
		"2130706433",
		"0x7f000001",
		"0177.0.0.1",
	}
	for _, h := range blockedPublicMode {
		if err := ValidateHostAccess(h, false); err == nil {
			t.Errorf("ValidateHostAccess(%q, false) = nil, want error", h)
		}
	}

	// Allowed when allowPrivateLAN == false
	allowedPublic := []string{
		"region-42.seetacloud.com",
		"ssh4.vast.ai",
		"1.2.3.4",
		"8.8.8.8",
		"2606:4700:4700::1111",
	}
	for _, h := range allowedPublic {
		if err := ValidateHostAccess(h, false); err != nil {
			t.Errorf("ValidateHostAccess(%q, false) unexpected error: %v", h, err)
		}
	}

	// Allowed when allowPrivateLAN == true (home GPU rigs / lab LAN)
	allowedLAN := []string{
		"192.168.1.50",
		"10.0.0.5",
		"172.16.12.4",
		"127.0.0.1",
		"localhost",
		"::1",
		"100.64.0.2",
	}
	for _, h := range allowedLAN {
		if err := ValidateHostAccess(h, true); err != nil {
			t.Errorf("ValidateHostAccess(%q, true) unexpected error: %v", h, err)
		}
	}

	// Always blocked even with allowPrivateLAN == true
	alwaysBlocked := []string{
		"0.0.0.0",
		"::",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"metadata.google.internal",
		"224.0.0.1",
	}
	for _, h := range alwaysBlocked {
		if err := ValidateHostAccess(h, true); err == nil {
			t.Errorf("ValidateHostAccess(%q, true) = nil, want error", h)
		}
	}
}

func TestTOFUHostKeyPinning(t *testing.T) {
	srv := newMockSSHServer(t, "s3cret", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. TOFU capture when ExpectedHostKeyFP is empty
	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "s3cret",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("TOFU Dial failed: %v", err)
	}
	observed := client.ObservedHostKeyFP()
	if observed == "" || observed != srv.hostFP {
		t.Fatalf("ObservedHostKeyFP() = %q, want %q", observed, srv.hostFP)
	}

	// 2. Reconnect after MITM host-key rotation MUST be rejected (TOFU sticky pinning)
	srv.rotateHostKey(t)
	if err := client.Reconnect(ctx); !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("Reconnect after host-key rotation: got %v, want ErrHostKeyMismatch", err)
	}
	_ = client.Close()

	// 3. Explicit ExpectedHostKeyFP matching current key succeeds
	currentFP := srv.hostFP
	client2, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "s3cret",
		ExpectedHostKeyFP: currentFP,
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Pinned Dial failed: %v", err)
	}
	_ = client2.Close()

	// 4. Explicit ExpectedHostKeyFP mismatch rejected
	_, err = Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "s3cret",
		ExpectedHostKeyFP: "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		KeepAliveInterval: -1,
	})
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("Mismatched fingerprint Dial: got %v, want ErrHostKeyMismatch", err)
	}
}

func TestPublicKeyAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("unencrypted ed25519 key", func(t *testing.T) {
		keyPEM, pub := generateTestClientKey(t, "")
		srv := newMockSSHServer(t, "", pub)
		host, port := srv.addr()

		client, err := Dial(ctx, Config{
			Host:              host,
			Port:              port,
			User:              "ubuntu",
			PrivateKeyPEM:     keyPEM,
			KeepAliveInterval: -1,
		})
		if err != nil {
			t.Fatalf("Dial with publickey failed: %v", err)
		}
		defer func() { _ = client.Close() }()

		res, err := client.Exec(ctx, "hello", nil)
		if err != nil {
			t.Fatalf("Exec failed: %v", err)
		}
		if res.Stdout != "ok:hello" {
			t.Fatalf("Stdout = %q, want %q", res.Stdout, "ok:hello")
		}
	})

	t.Run("passphrase-protected ed25519 key", func(t *testing.T) {
		keyPEM, pub := generateTestClientKey(t, "pass-phrase-99")
		srv := newMockSSHServer(t, "", pub)
		host, port := srv.addr()

		client, err := Dial(ctx, Config{
			Host:              host,
			Port:              port,
			User:              "ubuntu",
			PrivateKeyPEM:     keyPEM,
			KeyPassphrase:     "pass-phrase-99",
			KeepAliveInterval: -1,
		})
		if err != nil {
			t.Fatalf("Dial with encrypted publickey failed: %v", err)
		}
		_ = client.Close()
	})
}

func TestExecWithEnvAndQuoting(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Verify CUDA_VISIBLE_DEVICES and shell-hostile value are safely single-quoted
	trickyVal := "a'b; $(whoami) `id` | rm -rf /"
	res, err := client.Exec(ctx, "print-env-cuda", map[string]string{
		"CUDA_VISIBLE_DEVICES": "0,1",
		"EXTRA_VAL":            trickyVal,
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	want := "0,1|" + trickyVal
	if res.Stdout != want {
		t.Fatalf("Exec stdout = %q, want %q", res.Stdout, want)
	}

	// Verify buildEnvPrefix literally quotes hostile characters
	prefix, err := buildEnvPrefix(map[string]string{
		"CUDA_VISIBLE_DEVICES": "0,1",
		"HOSTILE":              "x';id",
	})
	if err != nil {
		t.Fatalf("buildEnvPrefix failed: %v", err)
	}
	wantPrefix := "export CUDA_VISIBLE_DEVICES='0,1' HOSTILE='x'\\'';id'; "
	if prefix != wantPrefix {
		t.Fatalf("buildEnvPrefix = %q, want %q", prefix, wantPrefix)
	}

	// Invalid env keys rejected before touching SSH
	if _, err := client.Exec(ctx, "echo hi", map[string]string{"BAD;KEY": "1"}); !errors.Is(err, ErrInvalidEnvVar) {
		t.Fatalf("expected ErrInvalidEnvVar for bad key, got %v", err)
	}
	if _, err := client.Exec(ctx, "echo hi", map[string]string{"OK_KEY": "bad\x00val"}); !errors.Is(err, ErrInvalidEnvVar) {
		t.Fatalf("expected ErrInvalidEnvVar for NUL value, got %v", err)
	}

	// Non-zero exit returns populated ExecResult and wrapped ExitError
	res, err = client.Exec(ctx, "exit-42", nil)
	if err == nil {
		t.Fatalf("expected error on non-zero exit")
	}
	if res == nil || res.ExitCode != 42 || res.Stdout != "partial-out" || res.Stderr != "boom-err" {
		t.Fatalf("unexpected non-zero ExecResult: %+v", res)
	}

	// ExecDetached parses PID
	pid, err := client.ExecDetached(ctx, "python3 main.py", map[string]string{"CUDA_VISIBLE_DEVICES": "2,3"}, "/tmp/colabhive_test/app.log")
	if err != nil {
		t.Fatalf("ExecDetached failed: %v", err)
	}
	if pid != 42424 {
		t.Fatalf("ExecDetached pid = %d, want 42424", pid)
	}
}

func TestExecContextCancellation(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	srv.execHandler = func(cmd string, _ []byte) ([]byte, []byte, int) {
		close(started)
		<-release
		return []byte("done"), nil, 0
	}

	host, port := srv.addr()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	execCtx, execCancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, e := client.Exec(execCtx, "sleep 60", nil)
		errCh <- e
	}()

	<-started
	execCancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not honor context cancellation promptly")
	}
}

func TestUploadDownloadListDelete(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Binary payload with NUL bytes, arbitrary high bytes, and a filename containing spaces & single quote
	payload := []byte{0x00, 0x01, 0x02, 0xfe, 0xff, '\n', '\r', '\'', '"', '$'}
	payload = append(payload, bytes.Repeat([]byte("safetensors-chunk-"), 200)...)
	remoteFile := "/tmp/colabhive_io/it's a model.bin"

	if err := client.UploadBytes(ctx, remoteFile, payload); err != nil {
		t.Fatalf("UploadBytes failed: %v", err)
	}
	if err := client.UploadBytes(ctx, "/tmp/colabhive_io/nested/config.json", []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("UploadBytes nested failed: %v", err)
	}

	got, err := client.DownloadBytes(ctx, remoteFile)
	if err != nil {
		t.Fatalf("DownloadBytes failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("DownloadBytes mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}

	entries, err := client.ListDir(ctx, "/tmp/colabhive_io")
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ListDir returned %d entries (%+v), want 2", len(entries), entries)
	}
	if !entries[0].IsDir || entries[0].Name != "nested" {
		t.Fatalf("expected first entry to be dir 'nested', got %+v", entries[0])
	}
	if entries[1].IsDir || entries[1].Name != "it's a model.bin" || entries[1].Size != int64(len(payload)) {
		t.Fatalf("unexpected file entry: %+v", entries[1])
	}

	if err := client.DeletePath(ctx, remoteFile); err != nil {
		t.Fatalf("DeletePath failed: %v", err)
	}
	if _, err := client.DownloadBytes(ctx, remoteFile); err == nil {
		t.Fatalf("expected DownloadBytes after DeletePath to fail")
	}

	// DeletePath refuses protected roots
	for _, dangerous := range []string{"/", "/root", "/etc", "/tmp/colabhive_io/../../etc"} {
		if err := client.DeletePath(ctx, dangerous); !errors.Is(err, ErrUnsafeRemotePath) {
			t.Errorf("DeletePath(%q) = %v, want ErrUnsafeRemotePath", dangerous, err)
		}
	}
}

func TestDialContextDirectTCPIP(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	// Target HTTP + SSE + WebSocket (/ws) backend reachable via SSH direct-tcpip
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "echo:%s", r.URL.Query().Get("id"))
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for i := 1; i <= 3; i++ {
				_, _ = fmt.Fprintf(w, "data: chunk-%d\n\n", i)
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "/ws":
			wsConn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = wsConn.Close() }()
			mt, msg, err := wsConn.ReadMessage()
			if err != nil {
				return
			}
			_ = wsConn.WriteMessage(mt, append([]byte("ws-ack:"), msg...))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sshClient, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = sshClient.Close() }()

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext:         sshClient.DialContext,
			MaxIdleConnsPerHost: 20,
		},
		Timeout: 10 * time.Second,
	}

	// Concurrent HTTP requests over direct-tcpip
	const concurrency = 16
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			resp, err := httpClient.Get(fmt.Sprintf("%s/echo?id=%d", backend.URL, id))
			if err != nil {
				errCh <- fmt.Errorf("req %d: %w", id, err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				errCh <- fmt.Errorf("req %d read: %w", id, err)
				return
			}
			want := fmt.Sprintf("echo:%d", id)
			if string(body) != want {
				errCh <- fmt.Errorf("req %d body = %q, want %q", id, string(body), want)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Streaming SSE over direct-tcpip
	resp, err := httpClient.Get(backend.URL + "/events")
	if err != nil {
		t.Fatalf("SSE request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	sseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("SSE read failed: %v", err)
	}
	if !strings.Contains(string(sseBody), "data: chunk-1") || !strings.Contains(string(sseBody), "data: chunk-3") {
		t.Fatalf("unexpected SSE body: %q", string(sseBody))
	}

	// WebSocket (/ws — ComfyUI Desktop style) over SSH direct-tcpip
	wsURL := "ws" + strings.TrimPrefix(backend.URL, "http") + "/ws"
	wsDialer := &websocket.Dialer{
		NetDialContext:   sshClient.DialContext,
		HandshakeTimeout: 5 * time.Second,
	}
	wsConn, _, err := wsDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket dial over direct-tcpip failed: %v", err)
	}
	defer func() { _ = wsConn.Close() }()
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("comfy-prompt-1")); err != nil {
		t.Fatalf("WebSocket write failed: %v", err)
	}
	_, wsReply, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("WebSocket read failed: %v", err)
	}
	if string(wsReply) != "ws-ack:comfy-prompt-1" {
		t.Fatalf("WebSocket reply = %q, want %q", string(wsReply), "ws-ack:comfy-prompt-1")
	}
}

func TestHTTPConnectProxyDial(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	sshHost, sshPort := srv.addr()

	// Minimal local HTTP CONNECT proxy validating Basic auth
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer func() { _ = proxyLn.Close() }()

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("puser:ppass"))
	var proxyUsed atomic.Bool

	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				if req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Auth Required\r\n\r\n")
					return
				}
				up, err := net.DialTimeout("tcp", req.Host, 5*time.Second)
				if err != nil {
					_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = up.Close() }()
				proxyUsed.Store(true)
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")

				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _, _ = io.Copy(up, br) }()
				go func() { defer wg.Done(); _, _ = io.Copy(conn, up) }()
				wg.Wait()
			}(c)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              sshHost,
		Port:              sshPort,
		User:              "root",
		Password:          "pw",
		ProxyURL:          fmt.Sprintf("http://puser:ppass@%s", proxyLn.Addr().String()),
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial via HTTP CONNECT proxy failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	if !proxyUsed.Load() {
		t.Fatal("expected SSH connection to traverse HTTP CONNECT proxy")
	}
	res, err := client.Exec(ctx, "proxied-ok", nil)
	if err != nil || res.Stdout != "ok:proxied-ok" {
		t.Fatalf("Exec over proxy failed: res=%+v err=%v", res, err)
	}
}

func TestParseNvidiaSMICSVAndPickFreeGPUs(t *testing.T) {
	// Realistic 8x A100 80GB multi-tenant rental CSV with busy tenants + [N/A] / [Not Supported] fields
	csvRaw := strings.Join([]string{
		"0, NVIDIA A100-SXM4-80GB, 81920, 68000, 95, 72",
		"1, NVIDIA A100-SXM4-80GB, 81920, 41000, 60, 64",
		"2, NVIDIA A100-SXM4-80GB, 81920, 9000, 5, 38",   // >10% VRAM (10.99%) -> not idle
		"3, NVIDIA A100-SXM4-80GB, 81920, 512, 22, 41",   // >=15% util -> not idle
		"4, NVIDIA A100-SXM4-80GB, 81920, 420, 0, 31",    // idle
		"5, NVIDIA A100-SXM4-80GB, 81920, 100, [N/A], [Not Supported]", // idle (MIG/container N/A)
		"6, NVIDIA A100-SXM4-80GB, 81920, 75000, 99, 77", // busy
		"7, NVIDIA A100-SXM4-80GB, 81920, 250, 2, 33",    // idle
	}, "\n")

	slots, err := ParseNvidiaSMICSV(csvRaw)
	if err != nil {
		t.Fatalf("ParseNvidiaSMICSV failed: %v", err)
	}
	if len(slots) != 8 {
		t.Fatalf("got %d slots, want 8", len(slots))
	}

	// Verify [N/A] / [Not Supported] handling on GPU 5
	if slots[5].VRAMTotalMB != 81920 || slots[5].VRAMUsedMB != 100 || slots[5].VRAMFreeMB != 81820 || !slots[5].Idle {
		t.Fatalf("unexpected GPU 5 slot: %+v", slots[5])
	}
	if slots[0].Idle || slots[1].Idle || slots[2].Idle || slots[3].Idle || slots[6].Idle {
		t.Fatalf("busy/semi-busy GPUs 0,1,2,3,6 must not be marked Idle")
	}
	if !slots[4].Idle || !slots[5].Idle || !slots[7].Idle {
		t.Fatalf("idle GPUs 4,5,7 must be marked Idle")
	}

	// Pick 2 GPUs with no preference -> should pick top 2 idle by most free VRAM: [5, 7]
	picked, err := PickFreeGPUs(slots, 2, 40000, nil)
	if err != nil {
		t.Fatalf("PickFreeGPUs(2) failed: %v", err)
	}
	if len(picked) != 2 || picked[0] != 5 || picked[1] != 7 {
		t.Fatalf("PickFreeGPUs(2, 40000, nil) = %v, want [5 7]", picked)
	}

	// Preferred includes busy GPU 0 and idle GPU 4 -> MUST skip busy GPU 0 and pick idle [4, 5]
	picked, err = PickFreeGPUs(slots, 2, 40000, []int{0, 4})
	if err != nil {
		t.Fatalf("PickFreeGPUs with preferred failed: %v", err)
	}
	if len(picked) != 2 || picked[0] != 4 || picked[1] != 5 {
		t.Fatalf("PickFreeGPUs(2, 40000, [0,4]) = %v, want [4 5]", picked)
	}

	// Requesting more GPUs than meet minFreeMB fails cleanly
	if _, err := PickFreeGPUs(slots, 6, 70000, nil); err == nil {
		t.Fatal("expected error when fewer than requested GPUs meet minFreeMB")
	}

	// Invalid counts fail cleanly
	if _, err := PickFreeGPUs(slots, 0, 0, nil); err == nil {
		t.Fatal("expected error for count=0")
	}
	if _, err := PickFreeGPUs(slots, 9, 0, nil); err == nil {
		t.Fatal("expected error for count > len(slots)")
	}
}

func TestProbeGPUsEndToEnd(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	info, err := ProbeGPUs(ctx, client)
	if err != nil {
		t.Fatalf("ProbeGPUs failed: %v", err)
	}
	if info.Hostname != "autodl-a100-node01" {
		t.Errorf("Hostname = %q, want autodl-a100-node01", info.Hostname)
	}
	if info.OS != "Ubuntu 22.04.4 LTS" {
		t.Errorf("OS = %q, want Ubuntu 22.04.4 LTS", info.OS)
	}
	if info.FreeDiskGB != 500 {
		t.Errorf("FreeDiskGB = %v, want 500", info.FreeDiskGB)
	}
	if !info.HasPython3 || !info.HasDocker || !info.HasOllama || !info.HasNvidiaSMI {
		t.Errorf("unexpected tool flags: %+v", info)
	}
	if len(info.GPUs) != 3 || info.FreeGPUCount != 2 {
		t.Errorf("GPUs=%d FreeGPUCount=%d, want 3 and 2", len(info.GPUs), info.FreeGPUCount)
	}
	if info.HostKeyFP != srv.hostFP {
		t.Errorf("HostKeyFP = %q, want %q", info.HostKeyFP, srv.hostFP)
	}
}

func TestWipeWorkspaceSafety(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	refused := []string{
		"",
		"/",
		"~",
		"~/.colabhive_work",
		"$HOME",
		"$HOME/.colabhive_work",
		"/root",
		"/etc",
		"/etc/.colabhive_work",
		"/home",
		"/home/ubuntu",
		"/tmp",
		"/tmp/colabhive_*",
		"/root/.colabhive_work/../",
		"/tmp/colabhive_123/../../etc",
		"/.colabhive_work",
		"colabhive_work",
		"/workspace/my_project",
	}
	for _, bad := range refused {
		if err := client.WipeWorkspace(ctx, bad); !errors.Is(err, ErrUnsafeWorkDir) {
			t.Errorf("WipeWorkspace(%q) = %v, want ErrUnsafeWorkDir", bad, err)
		}
	}

	// Valid dedicated workspaces succeed and wipe uploaded files
	validDirs := []string{
		"/root/.colabhive_work",
		"/tmp/colabhive_sess_42",
		"/autodl-tmp/.colabhive_work/job-1",
	}
	for _, dir := range validDirs {
		testFile := path.Join(dir, "weights.bin")
		if err := client.UploadBytes(ctx, testFile, []byte("secret-model")); err != nil {
			t.Fatalf("UploadBytes(%q) failed: %v", testFile, err)
		}
		if err := client.WipeWorkspace(ctx, dir); err != nil {
			t.Fatalf("WipeWorkspace(%q) failed: %v", dir, err)
		}
		if _, err := client.DownloadBytes(ctx, testFile); err == nil {
			t.Errorf("file %q still exists after WipeWorkspace(%q)", testFile, dir)
		}
	}
}

func TestKeepAliveAndReconnect(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Wait for keepalive@openssh.com requests to reach the mock server
	deadline := time.Now().Add(2 * time.Second)
	for srv.keepaliveHits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.keepaliveHits.Load() < 2 {
		t.Fatalf("expected >= 2 keepalive requests, got %d", srv.keepaliveHits.Load())
	}

	// Drop all connections server-side and verify Exec transparently reconnects
	srv.dropAllConnections()
	time.Sleep(30 * time.Millisecond)

	res, err := client.Exec(ctx, "after-drop", nil)
	if err != nil {
		t.Fatalf("Exec after server drop failed: %v", err)
	}
	if res.Stdout != "ok:after-drop" {
		t.Fatalf("Stdout = %q, want ok:after-drop", res.Stdout)
	}
}

func TestSecretRedaction(t *testing.T) {
	cfg := Config{
		Host:          "1.2.3.4",
		Port:          2222,
		User:          "root",
		Password:      "super-secret-password-999",
		KeyPassphrase: "super-secret-passphrase",
		ProxyURL:      "http://proxyuser:proxysecret@127.0.0.1:8080",
	}
	cfgStr := cfg.String()
	for _, secret := range []string{"super-secret-password-999", "super-secret-passphrase", "proxysecret"} {
		if strings.Contains(cfgStr, secret) {
			t.Fatalf("Config.String() leaked secret %q: %s", secret, cfgStr)
		}
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	clientStr := client.String()
	for _, secret := range []string{"super-secret-password-999", "super-secret-passphrase", "proxysecret"} {
		if strings.Contains(clientStr, secret) {
			t.Fatalf("Client.String() leaked secret %q: %s", secret, clientStr)
		}
	}
}

func TestTunnelConnDeadlinesDoNotKillIdleWebSocket(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = wsConn.Close() }()
		for {
			mt, msg, err := wsConn.ReadMessage()
			if err != nil {
				return
			}
			if err := wsConn.WriteMessage(mt, append([]byte("ws-ack:"), msg...)); err != nil {
				return
			}
		}
	}))
	defer backend.Close()

	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sshClient, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = sshClient.Close() }()

	wsURL := "ws" + strings.TrimPrefix(backend.URL, "http") + "/ws"
	wsDialer := &websocket.Dialer{
		NetDialContext:   sshClient.DialContext,
		HandshakeTimeout: 5 * time.Second,
	}
	wsConn, _, err := wsDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket dial failed: %v", err)
	}
	defer func() { _ = wsConn.Close() }()

	// WriteControl sets a short write deadline and does NOT clear it after returning.
	// Verify the idle connection is NOT killed after that deadline elapses.
	if err := wsConn.WriteControl(websocket.PingMessage, []byte("hb"), time.Now().Add(40*time.Millisecond)); err != nil {
		t.Fatalf("WriteControl Ping failed: %v", err)
	}
	time.Sleep(120 * time.Millisecond)

	// Clear write deadline (or set a fresh one) and confirm the WebSocket is still healthy.
	if err := wsConn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline failed: %v", err)
	}
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("still-alive")); err != nil {
		t.Fatalf("WriteMessage after expired idle WriteControl deadline failed: %v", err)
	}
	_, reply, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage failed: %v", err)
	}
	if string(reply) != "ws-ack:still-alive" {
		t.Fatalf("reply = %q, want ws-ack:still-alive", string(reply))
	}

	// Verify an actively blocked Read DOES honor SetReadDeadline and returns a timeout net.Error
	// (gorilla/websocket wraps os.ErrDeadlineExceeded in its own net.Error with Timeout() == true).
	if err := wsConn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline failed: %v", err)
	}
	_, _, err = wsConn.ReadMessage()
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("blocked ReadMessage after read deadline = %v, want net.Error with Timeout()==true", err)
	}

	// Verify raw tunnel conn directly returns os.ErrDeadlineExceeded on an in-flight read timeout.
	rawConn, err := sshClient.DialContext(ctx, "tcp", strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatalf("DialContext raw failed: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	_ = rawConn.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
	buf := make([]byte, 16)
	if _, err := rawConn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("raw tunnel conn blocked Read = %v, want os.ErrDeadlineExceeded", err)
	}
}

func TestResolvedIPDialControlSSRF(t *testing.T) {
	strictCtrl := makeDialAccessControl(false)
	for _, blockedAddr := range []string{
		"127.0.0.1:22",
		"[::1]:22",
		"10.0.0.1:22",
		"172.16.0.5:22",
		"192.168.1.50:22",
		"169.254.169.254:80",
		"[fe80::1%eth0]:22",
		"[::ffff:127.0.0.1]:22",
		"0.0.0.0:22",
	} {
		if err := strictCtrl("tcp4", blockedAddr, nil); !errors.Is(err, ErrHostAccessDenied) {
			t.Errorf("strict Control(%q) = %v, want ErrHostAccessDenied", blockedAddr, err)
		}
	}
	if err := strictCtrl("tcp4", "1.1.1.1:22", nil); err != nil {
		t.Errorf("strict Control(public IP) unexpected error: %v", err)
	}

	// Private LAN mode permits RFC1918/loopback but STILL blocks IMDS & unspecified on resolved IPs.
	lanCtrl := makeDialAccessControl(true)
	for _, allowedAddr := range []string{"127.0.0.1:22", "192.168.1.50:22", "10.0.0.5:22"} {
		if err := lanCtrl("tcp4", allowedAddr, nil); err != nil {
			t.Errorf("LAN Control(%q) unexpected error: %v", allowedAddr, err)
		}
	}
	for _, imdsAddr := range []string{"169.254.169.254:80", "[fd00:ec2::254]:80", "0.0.0.0:22"} {
		if err := lanCtrl("tcp4", imdsAddr, nil); !errors.Is(err, ErrHostAccessDenied) {
			t.Errorf("LAN Control(%q) = %v, want ErrHostAccessDenied", imdsAddr, err)
		}
	}

	// End-to-end DNS resolution -> Control interception before connect().
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer func() { _ = ln.Close() }()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	d := &net.Dialer{
		Timeout: 2 * time.Second,
		Control: makeDialAccessControl(false),
	}
	conn, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort("localhost", portStr))
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, ErrHostAccessDenied) {
		t.Fatalf("DialContext(localhost) with strict Control = %v, want ErrHostAccessDenied", err)
	}
}

func TestDeletePathSystemPrefixes(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = client.Close() }()

	for _, sysPath := range []string{
		"/etc/passwd",
		"/usr/bin/python3",
		"/bin/sh",
		"/sbin/init",
		"/lib/x86_64-linux-gnu/libc.so.6",
		"/boot/vmlinuz",
		"/dev/null",
		"/proc/self/environ",
		"/sys/kernel",
		"/run/docker.sock",
	} {
		if err := client.DeletePath(ctx, sysPath); !errors.Is(err, ErrUnsafeRemotePath) {
			t.Errorf("DeletePath(%q) = %v, want ErrUnsafeRemotePath", sysPath, err)
		}
	}
}
