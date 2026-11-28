package sshtunnel

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatch1ParseSSHCommandRealPlatformsAndSanitizedErrors(t *testing.T) {
	t.Run("RunPod copy-paste with tilde key path", func(t *testing.T) {
		host, port, user, err := ParseSSHCommand("ssh root@69.30.85.12 -p 22104 -i ~/.ssh/id_ed25519")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if host != "69.30.85.12" || port != 22104 || user != "root" {
			t.Fatalf("got %s:%d@%s", host, port, user)
		}
	})

	t.Run("Vast copy-paste with -L port forward", func(t *testing.T) {
		host, port, user, err := ParseSSHCommand("ssh -p 41234 root@ssh4.vast.ai -L 8080:localhost:8080")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if host != "ssh4.vast.ai" || port != 41234 || user != "root" {
			t.Fatalf("got %s:%d@%s", host, port, user)
		}
	})

	t.Run("Safe -o options allowed, ProxyCommand and -J rejected clearly", func(t *testing.T) {
		host, port, user, err := ParseSSHCommand("ssh -o StrictHostKeyChecking=no -p 2222 ubuntu@gpu.example.com")
		if err != nil || host != "gpu.example.com" || port != 2222 || user != "ubuntu" {
			t.Fatalf("expected valid parse, got %s:%d@%s err=%v", host, port, user, err)
		}
		if _, _, _, err := ParseSSHCommand("ssh -o ProxyCommand=evil root@gpu.example.com"); err == nil {
			t.Fatalf("expected ProxyCommand to be rejected")
		}
		if _, _, _, err := ParseSSHCommand("ssh -J bastion root@10.0.0.5"); err == nil || !strings.Contains(err.Error(), "ProxyJump") {
			t.Fatalf("expected clear ProxyJump error, got %v", err)
		}
	})

	t.Run("Parse errors do not echo sshpass password", func(t *testing.T) {
		const secret = "SuperSecretPwd9988"
		_, _, _, err := ParseSSHCommand("sshpass -p " + secret + " ssh root@gpu.example.com")
		if err == nil {
			t.Fatalf("expected error for sshpass input")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error echoed secret token: %v", err)
		}
	})
}

func TestBatch1HostAccessInternalAndIMDS(t *testing.T) {
	// LAN mode must allow corporate/lab .internal hosts while still blocking exact cloud metadata hosts & IMDS IPs.
	if err := ValidateHostAccess("gpu01.lab.internal", true); err != nil {
		t.Fatalf("LAN mode should permit .internal lab host: %v", err)
	}
	if err := ValidateHostAccess("gpu01.lab.internal", false); !errors.Is(err, ErrHostAccessDenied) {
		t.Fatalf("Cloud mode must block .internal host, got %v", err)
	}
	for _, blocked := range []string{
		"metadata.google.internal",
		"169.254.169.254",
		"169.254.170.2",
		"169.254.0.23",
		"100.100.100.200",
		"192.0.0.192",
		"fd00:ec2::254",
	} {
		if err := ValidateHostAccess(blocked, true); !errors.Is(err, ErrHostAccessDenied) {
			t.Fatalf("IMDS host/IP %q must be blocked even in LAN mode, got %v", blocked, err)
		}
	}
}

func TestBatch1DeletePathWorkspaceJailAndUNCKeyGuard(t *testing.T) {
	wd := "/root/autodl-tmp/.colabhive_work/sess_abc"
	for _, bad := range []string{
		"/root/autodl-tmp",
		"/root/autodl-tmp/.colabhive_work/sess_abc/../../",
		"/root/autodl-tmp/.colabhive_work/sess_abc",
		"/root/.ssh/authorized_keys",
		"/home/alice",
		"/var/lib/docker",
		"/workspace",
	} {
		if _, err := ValidateDeletablePathInWorkspace(bad, wd); !errors.Is(err, ErrUnsafeRemotePath) {
			t.Fatalf("expected ErrUnsafeRemotePath for %q, got %v", bad, err)
		}
	}
	if got, err := ValidateDeletablePathInWorkspace(wd+"/outputs/ckpt.pt", wd); err != nil || got != wd+"/outputs/ckpt.pt" {
		t.Fatalf("expected valid workspace file to pass, got %q err=%v", got, err)
	}

	// UNC path must fail BEFORE EvalSymlinks/OS touch
	tmpSSH := filepath.Join(t.TempDir(), ".ssh")
	if err := os.MkdirAll(tmpSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, unc := range []string{`\\attacker.invalid\share\id_ed25519`, `//attacker.invalid/share/id_ed25519`, `\\?\C:\Windows\win.ini`} {
		if _, _, err := readLocalSSHKeyFromDir(tmpSSH, unc); !errors.Is(err, ErrLocalKeyAccessDenied) {
			t.Fatalf("expected ErrLocalKeyAccessDenied for UNC %q, got %v", unc, err)
		}
	}
}
