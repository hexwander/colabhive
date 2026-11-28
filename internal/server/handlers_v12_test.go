package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/mcp"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/router"
	"github.com/colabhive/colabhive/internal/store"
)

type srvMockSSH struct {
	ln       net.Listener
	signer   ssh.Signer
	fp       string
	password string

	mu        sync.Mutex
	wipedCmds []string
}

func startSrvMockSSH(t *testing.T, password string) *srvMockSSH {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &srvMockSSH{
		ln:       ln,
		signer:   signer,
		fp:       ssh.FingerprintSHA256(signer.PublicKey()),
		password: password,
	}
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handle(raw)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return m
}

func (m *srvMockSSH) handle(raw net.Conn) {
	defer raw.Close()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == m.password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("bad password")
		},
	}
	cfg.AddHostKey(m.signer)
	sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)

	type execReq struct{ Command string }
	type exitStatus struct{ Status uint32 }

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "nope")
			continue
		}
		ch, sReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for req := range sReqs {
				if req.Type != "exec" {
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
					continue
				}
				var p execReq
				_ = ssh.Unmarshal(req.Payload, &p)
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				go func(cmd string) {
					_, _ = io.ReadAll(ch)
					var out string
					switch {
					case strings.Contains(cmd, "===HOST==="):
						out = "===HOST===\nrtx-pro-6000-rig\n===OS===\nUbuntu 24.04 LTS\n===DISK===\n209715200\n===TOOLS===\npython3=1\ndocker=1\nollama=1\nnvidia-smi=1\n===GPU===\n0, NVIDIA RTX PRO 6000 Blackwell, 98304, 512, 0, 35\n"
					case strings.Contains(cmd, `printf '%s\n' "$HOME"`):
						out = "/root\n"
					case strings.Contains(cmd, "rm -rf --"):
						m.mu.Lock()
						m.wipedCmds = append(m.wipedCmds, cmd)
						m.mu.Unlock()
					}
					_, _ = io.WriteString(ch, out)
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&exitStatus{Status: 0}))
					_ = ch.Close()
				}(p.Command)
			}
		}()
	}
}

func TestV12ProviderHTTPEndpointsAuthSSRFAndZeroLeak(t *testing.T) {
	ctx := context.Background()
	const adminTok = "ch_adm_v12_test_secret_token"
	const sshPass = "super-secret-ssh-pw-v12"

	mockSSH := startSrvMockSSH(t, sshPass)
	sshAddr := mockSSH.ln.Addr().(*net.TCPAddr)

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := newSrvTestHub()
	poolSvc := pool.NewConcreteService(st, hub, pool.Config{
		MasterSecret: "v12-http-master-key",
	})
	rtr := router.NewServiceWithDirs(st, poolSvc, hub, t.TempDir(), "", "", "linux")
	mcpSrv := mcp.NewServer(poolSvc, nil, rtr, hub)

	srv := New(st, poolSvc, nil, rtr, hub, mcpSrv, Config{
		Mode:       "local",
		AdminToken: adminTok,
		DataDir:    t.TempDir(),
	})
	defer srv.Close()
	handler := srv.Handler()

	// Create a scoped Agent API key to verify strict admin-only enforcement on all SSH provider endpoints.
	agentKey, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{Name: "Scoped Bot"})
	if err != nil {
		t.Fatal(err)
	}

	doReq := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 1. Auth/Admin middleware checks (401 unauthenticated, 403 scoped ch_sk_...)
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/providers/ssh/local-keys"},
		{http.MethodPost, "/api/v1/providers/ssh/probe"},
		{http.MethodPost, "/api/v1/providers/ssh/connect"},
		{http.MethodPost, "/api/v1/accounts/acc_123/wipe"},
	} {
		if rr := doReq(ep.method, ep.path, "", nil); rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: got %d, want 401", ep.method, ep.path, rr.Code)
		}
		if rr := doReq(ep.method, ep.path, agentKey.RawKey, nil); rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s with scoped ch_sk_: got %d, want 403", ep.method, ep.path, rr.Code)
		}
	}

	// 1b. GET /api/v1/providers/ssh/local-keys succeeds in desktop/local mode (metadata only)
	localKeysRR := doReq(http.MethodGet, "/api/v1/providers/ssh/local-keys", adminTok, nil)
	if localKeysRR.Code != http.StatusOK {
		t.Fatalf("local-keys HTTP %d: %s", localKeysRR.Code, localKeysRR.Body.String())
	}
	if strings.Contains(localKeysRR.Body.String(), "PRIVATE KEY") {
		t.Fatalf("local-keys leaked private key material!")
	}

	// 2. POST /api/v1/providers/ssh/probe
	sshCmd := fmt.Sprintf("ssh -p %d root@%s", sshAddr.Port, sshAddr.IP.String())
	probeRR := doReq(http.MethodPost, "/api/v1/providers/ssh/probe", adminTok, models.SSHConnectRequest{
		SSHCommand: sshCmd,
		Password:   sshPass,
	})
	if probeRR.Code != http.StatusOK {
		t.Fatalf("ssh probe HTTP %d: %s", probeRR.Code, probeRR.Body.String())
	}
	var probeRes models.SSHProbeResult
	if err := json.Unmarshal(probeRR.Body.Bytes(), &probeRes); err != nil {
		t.Fatal(err)
	}
	if !probeRes.Reachable || probeRes.GPUCount != 1 || probeRes.GPUs[0].Tier != models.AcceleratorG4 || probeRes.HostKeyFP != mockSSH.fp {
		t.Fatalf("unexpected probe response: %+v", probeRes)
	}
	if strings.Contains(probeRR.Body.String(), sshPass) {
		t.Fatalf("ssh probe response leaked password: %s", probeRR.Body.String())
	}

	// 3. POST /api/v1/providers/ssh/connect
	connSSHRR := doReq(http.MethodPost, "/api/v1/providers/ssh/connect", adminTok, models.SSHConnectRequest{
		SSHCommand:        sshCmd,
		Password:          sshPass,
		ExpectedHostKeyFP: probeRes.HostKeyFP,
		Alias:             "Lab RTX PRO 6000",
	})
	if connSSHRR.Code != http.StatusOK {
		t.Fatalf("ssh connect HTTP %d: %s", connSSHRR.Code, connSSHRR.Body.String())
	}
	if strings.Contains(connSSHRR.Body.String(), sshPass) || strings.Contains(connSSHRR.Body.String(), "v1:") {
		t.Fatalf("ssh connect leaked secret: %s", connSSHRR.Body.String())
	}
	var sshAcc models.Account
	_ = json.Unmarshal(connSSHRR.Body.Bytes(), &sshAcc)
	if sshAcc.Provider != models.ProviderSSH || sshAcc.ProviderMeta.SSHHostKeyFP != mockSSH.fp {
		t.Fatalf("unexpected connected SSH account: %+v", sshAcc)
	}

	// Verify GET /api/v1/accounts NEVER leaks any secrets
	listRR := doReq(http.MethodGet, "/api/v1/accounts", adminTok, nil)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list accounts HTTP %d", listRR.Code)
	}
	for _, secret := range []string{sshPass, "v1:", "encrypted_provider_secret"} {
		if strings.Contains(listRR.Body.String(), secret) {
			t.Fatalf("GET /api/v1/accounts leaked %q: %s", secret, listRR.Body.String())
		}
	}

	// 4a. POST /api/v1/accounts/{id}/verify (SSH live 4-step verification)
	verifySSHRR := doReq(http.MethodPost, "/api/v1/accounts/"+sshAcc.ID+"/verify", adminTok, models.AccountVerifyRequest{
		RunKernelSmoke: false,
	})
	if verifySSHRR.Code != http.StatusOK {
		t.Fatalf("ssh verify HTTP %d: %s", verifySSHRR.Code, verifySSHRR.Body.String())
	}
	var sshVer models.AccountVerifyResult
	_ = json.Unmarshal(verifySSHRR.Body.Bytes(), &sshVer)
	if !sshVer.OverallOK || len(sshVer.Steps) != 4 {
		t.Fatalf("unexpected ssh verify response: %+v", sshVer)
	}
	if strings.Contains(verifySSHRR.Body.String(), sshPass) {
		t.Fatalf("ssh verify leaked password!")
	}

	// 4b. POST /api/v1/accounts/{id}/wipe (SSH)
	wipeSSHRR := doReq(http.MethodPost, "/api/v1/accounts/"+sshAcc.ID+"/wipe", adminTok, nil)
	if wipeSSHRR.Code != http.StatusOK {
		t.Fatalf("ssh wipe HTTP %d: %s", wipeSSHRR.Code, wipeSSHRR.Body.String())
	}
	var sshWipe models.ProviderWipeResult
	_ = json.Unmarshal(wipeSSHRR.Body.Bytes(), &sshWipe)
	if !sshWipe.Success || len(sshWipe.WipedPaths) != 1 || sshWipe.WipedPaths[0] != "/root/.colabhive_work" {
		t.Fatalf("unexpected ssh wipe response: %+v", sshWipe)
	}

	// 5. Cloud mode (`Mode: "cloud"`) MUST block loopback/LAN SSRF AND local-keys with 403 Forbidden!
	cloudSrv := New(st, poolSvc, nil, rtr, hub, mcpSrv, Config{
		Mode:       "cloud",
		AdminToken: adminTok,
		DataDir:    t.TempDir(),
	})
	defer cloudSrv.Close()

	cloudReq := httptest.NewRequest(http.MethodPost, "/api/v1/providers/ssh/probe",
		bytes.NewReader([]byte(fmt.Sprintf(`{"ssh_command":%q,"password":%q}`, sshCmd, sshPass))))
	cloudReq.Header.Set("Content-Type", "application/json")
	cloudReq.Header.Set("Authorization", "Bearer "+adminTok)
	cloudRR := httptest.NewRecorder()
	cloudSrv.Handler().ServeHTTP(cloudRR, cloudReq)
	if cloudRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for loopback SSRF in --mode cloud, got %d: %s", cloudRR.Code, cloudRR.Body.String())
	}

	cloudKeysReq := httptest.NewRequest(http.MethodGet, "/api/v1/providers/ssh/local-keys", nil)
	cloudKeysReq.Header.Set("Authorization", "Bearer "+adminTok)
	cloudKeysRR := httptest.NewRecorder()
	cloudSrv.Handler().ServeHTTP(cloudKeysRR, cloudKeysReq)
	if cloudKeysRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for local-keys in --mode cloud, got %d: %s", cloudKeysRR.Code, cloudKeysRR.Body.String())
	}
}
