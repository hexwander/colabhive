package sshtunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestParseNodeProbeOutput_FullHardwareAndCgroupCaps(t *testing.T) {
	raw := strings.Join([]string{
		"===HOST===",
		"autodl-container-9f2a",
		"===OS===",
		"Ubuntu 22.04.5 LTS",
		"===ARCH===",
		"x86_64",
		"===CPU===",
		"cores=24",
		"model=Intel(R) Xeon(R) Platinum 8470Q CPU @ 2.10GHz",
		"load1=2.45",
		"===MEM===",
		"host_total_kb=1056784384",  // 1007.8 GB physical host RAM
		"host_avail_kb=800000000",   // host available
		"cg_limit_bytes=98784247808", // 92.0 GB container cgroup limit!
		"cg_used_bytes=21474836480",  // 20.0 GB container used!
		"===DISK===",
		"524288000 104857600 419430400 /root/autodl-tmp", // 500 GB total, 100 GB used, 400 GB free
		"===DISKS===",
		"overlay|overlay|31457280|15728640|15728640|/",
		"/dev/nvme1n1|ext4|524288000|104857600|419430400|/root/autodl-tmp|writable",
		"/dev/nvme0n1|ext4|31457280|15728640|15728640|/home|writable",
		"===CUDA===",
		"cuda=12.6",
		"driver=560.35.03",
		"===TOOLS===",
		"python3=1",
		"python_path=/root/miniconda3/bin/python3",
		"python_ver=3.11.11",
		"pytorch=1",
		"jupyter=1",
		"uv=1",
		"docker=0",
		"ollama=1",
		"nvidia-smi=1",
		"===GPU===",
		"0, NVIDIA RTX 4090, 24564, 512, 3, 38, 42.6, 560.35.03",
		"1, NVIDIA RTX 4090, 24564, 20100, 94, 71, 388.4, 560.35.03",
	}, "\n") + "\n"

	info, err := ParseNodeProbeOutput(raw)
	if err != nil {
		t.Fatalf("ParseNodeProbeOutput failed: %v", err)
	}
	if info.Hostname != "autodl-container-9f2a" || info.OS != "Ubuntu 22.04.5 LTS" || info.Arch != "x86_64" {
		t.Fatalf("unexpected host/os/arch: %+v", info)
	}
	if info.CPUCores != 24 || info.LoadAvg1m != 2.45 {
		t.Fatalf("unexpected CPU cores/load: cores=%d load=%v", info.CPUCores, info.LoadAvg1m)
	}
	if !strings.Contains(info.CPUModel, "Xeon Platinum 8470Q") || strings.Contains(info.CPUModel, "(R)") {
		t.Fatalf("CPUModel not cleaned properly: %q", info.CPUModel)
	}
	// Cgroup memory cap (92 GB) MUST override 1007 GB physical host RAM!
	if info.RAMTotalGB != 92 || info.RAMUsedGB != 20 || info.RAMFreeGB != 72 {
		t.Fatalf("expected cgroup RAM 92/20/72 GB, got total=%v used=%v free=%v", info.RAMTotalGB, info.RAMUsedGB, info.RAMFreeGB)
	}
	if info.DiskTotalGB != 500 || info.DiskUsedGB != 100 || info.FreeDiskGB != 400 {
		t.Fatalf("expected workdir disk 500/100/400 GB, got total=%v used=%v free=%v", info.DiskTotalGB, info.DiskUsedGB, info.FreeDiskGB)
	}
	if info.RecommendedWorkDir != "/root/autodl-tmp/.colabhive_work" {
		t.Fatalf("expected RecommendedWorkDir=/root/autodl-tmp/.colabhive_work, got %q", info.RecommendedWorkDir)
	}
	if len(info.Disks) != 2 {
		t.Fatalf("expected 2 deduplicated mounts (/root/autodl-tmp and /), got %+v", info.Disks)
	}
	if !info.Disks[0].Recommended || info.Disks[0].MountPoint != "/root/autodl-tmp" {
		t.Fatalf("expected recommended data disk first, got %+v", info.Disks[0])
	}
	if info.CUDAVersion != "12.6" || info.DriverVersion != "560.35.03" {
		t.Fatalf("unexpected CUDA/Driver: cuda=%q driver=%q", info.CUDAVersion, info.DriverVersion)
	}
	if info.PythonPath != "/root/miniconda3/bin/python3" || info.PythonVersion != "3.11.11" || !info.HasPyTorch || !info.HasJupyter || !info.HasUV || !info.HasOllama || info.HasDocker {
		t.Fatalf("unexpected tool flags: %+v", info)
	}
	if len(info.GPUs) != 2 || info.FreeGPUCount != 1 {
		t.Fatalf("expected 2 GPUs (1 free), got %d (%d free)", len(info.GPUs), info.FreeGPUCount)
	}
	if info.GPUs[0].PowerWatts != 43 || info.GPUs[1].PowerWatts != 388 {
		t.Fatalf("expected rounded power watts 43W and 388W, got %dW and %dW", info.GPUs[0].PowerWatts, info.GPUs[1].PowerWatts)
	}
}

func TestParsePrivateKeySigner_PassphraseAndPuTTY(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519: %v", err)
	}

	plainBlock, err := ssh.MarshalPrivateKey(priv, "plain")
	if err != nil {
		t.Fatalf("marshal plain key: %v", err)
	}
	plainPEM := string(pem.EncodeToMemory(plainBlock))

	// CRLF + BOM + wrapping quotes should normalize and parse cleanly.
	messyPEM := "\uFEFF\"" + strings.ReplaceAll(plainPEM, "\n", "\r\n") + "\""
	signer, err := ParsePrivateKeySigner(messyPEM, "")
	if err != nil || signer == nil {
		t.Fatalf("expected messy plain PEM to parse cleanly, got err=%v", err)
	}

	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "enc", []byte("top-secret-pass"))
	if err != nil {
		t.Fatalf("marshal encrypted key: %v", err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))

	if _, err := ParsePrivateKeySigner(encPEM, ""); !errors.Is(err, ErrPassphraseRequired) {
		t.Fatalf("expected ErrPassphraseRequired, got %v", err)
	}
	if _, err := ParsePrivateKeySigner(encPEM, "wrong-pass"); !errors.Is(err, ErrInvalidPassphrase) {
		t.Fatalf("expected ErrInvalidPassphrase, got %v", err)
	}
	if signer, err := ParsePrivateKeySigner(encPEM, "top-secret-pass"); err != nil || signer == nil {
		t.Fatalf("expected encrypted PEM with valid passphrase to parse, got err=%v", err)
	}

	if _, err := ParsePrivateKeySigner("PuTTY-User-Key-File-3: ssh-ed25519\n...", ""); !errors.Is(err, ErrPuTTYKeyUnsupported) {
		t.Fatalf("expected ErrPuTTYKeyUnsupported for .ppk, got %v", err)
	}
}

func TestLocalSSHDiscoveryAndKeyJail(t *testing.T) {
	rootDir := t.TempDir()
	sshDir := filepath.Join(rootDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}

	// Secret outside ~/.ssh that MUST NEVER be readable via traversal!
	outsideKey := filepath.Join(rootDir, "outside.pem")
	_, priv1, _ := ed25519.GenerateKey(rand.Reader)
	block1, _ := ssh.MarshalPrivateKey(priv1, "k1")
	pem1 := pem.EncodeToMemory(block1)
	if err := os.WriteFile(outsideKey, pem1, 0o600); err != nil {
		t.Fatalf("write outside key: %v", err)
	}

	// Valid unencrypted key inside ~/.ssh
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem1, 0o600); err != nil {
		t.Fatalf("write id_ed25519: %v", err)
	}

	// Valid encrypted key + companion .pub inside ~/.ssh
	_, priv2, _ := ed25519.GenerateKey(rand.Reader)
	signer2, _ := ssh.NewSignerFromKey(priv2)
	block2, _ := ssh.MarshalPrivateKeyWithPassphrase(priv2, "k2", []byte("pass123"))
	if err := os.WriteFile(filepath.Join(sshDir, "id_lab_enc"), pem.EncodeToMemory(block2), 0o600); err != nil {
		t.Fatalf("write id_lab_enc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_lab_enc.pub"), ssh.MarshalAuthorizedKey(signer2.PublicKey()), 0o644); err != nil {
		t.Fatalf("write id_lab_enc.pub: %v", err)
	}

	// Sample ~/.ssh/config with wildcard + concrete host
	cfgText := strings.Join([]string{
		"Host *",
		"  ServerAliveInterval 30",
		"",
		"Host autodl-a100",
		"  HostName connect.bjb1.seetacloud.com",
		"  Port 34567",
		"  User root",
		"  IdentityFile ~/.ssh/id_ed25519",
	}, "\n")
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(cfgText), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	disc, err := discoverLocalSSHFromDir(sshDir)
	if err != nil {
		t.Fatalf("discoverLocalSSHFromDir failed: %v", err)
	}
	if len(disc.Keys) != 2 {
		t.Fatalf("expected 2 discovered keys, got %+v", disc.Keys)
	}
	if disc.Keys[0].Name != "id_ed25519" || disc.Keys[0].KeyType != "ED25519" || disc.Keys[0].Encrypted {
		t.Fatalf("unexpected first key metadata: %+v", disc.Keys[0])
	}
	if disc.Keys[1].Name != "id_lab_enc" || !disc.Keys[1].Encrypted || disc.Keys[1].KeyType != "ED25519" || disc.Keys[1].Fingerprint == "" {
		t.Fatalf("unexpected encrypted key metadata: %+v", disc.Keys[1])
	}
	if len(disc.ConfigHosts) != 1 || disc.ConfigHosts[0].Alias != "autodl-a100" || disc.ConfigHosts[0].Port != 34567 || disc.ConfigHosts[0].MatchedKeyName != "id_ed25519" {
		t.Fatalf("unexpected config hosts: %+v", disc.ConfigHosts)
	}

	// Valid read inside ~/.ssh succeeds
	loadedPEM, loadedName, err := readLocalSSHKeyFromDir(sshDir, "~/.ssh/id_ed25519")
	if err != nil || loadedName != "id_ed25519" || !strings.Contains(loadedPEM, "OPENSSH PRIVATE KEY") {
		t.Fatalf("expected id_ed25519 load to succeed, got name=%q err=%v", loadedName, err)
	}

	// Path traversal MUST fail with ErrLocalKeyAccessDenied!
	for _, badPath := range []string{"../outside.pem", "~/.ssh/../outside.pem", outsideKey} {
		if _, _, err := readLocalSSHKeyFromDir(sshDir, badPath); !errors.Is(err, ErrLocalKeyAccessDenied) {
			t.Fatalf("expected ErrLocalKeyAccessDenied for %q, got %v", badPath, err)
		}
	}
}
