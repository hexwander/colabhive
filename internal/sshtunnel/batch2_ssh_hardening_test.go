package sshtunnel

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHostKeyMismatchErrorAndCaptureHostKey(t *testing.T) {
	srv := newMockSSHServer(t, "pass-only-after-tofu", nil)
	host, port := srv.addr()

	// CaptureHostKey must extract FP & algo without requiring valid credentials.
	fp, algo, err := CaptureHostKey(context.Background(), Config{
		Host: host,
		Port: port,
		User: "root",
	})
	if err != nil {
		t.Fatalf("CaptureHostKey failed: %v", err)
	}
	if fp != srv.hostFP {
		t.Fatalf("captured FP mismatch: got %q want %q", fp, srv.hostFP)
	}
	if algo == "" {
		t.Fatalf("expected non-empty host key algo")
	}

	// Dialing with a wrong pinned FP must return typed HostKeyMismatchError matching ErrHostKeyMismatch.
	wrongFP := "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	_, err = Dial(context.Background(), Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pass-only-after-tofu",
		ExpectedHostKeyFP: wrongFP,
		KeepAliveInterval: -1,
	})
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("expected ErrHostKeyMismatch, got: %v", err)
	}
	var mismatch *HostKeyMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected *HostKeyMismatchError, got %T", err)
	}
	if mismatch.ExpectedFP != wrongFP || mismatch.ObservedFP != srv.hostFP {
		t.Fatalf("mismatch fields wrong: %+v", mismatch)
	}
}

func TestExecStreamIdleTimeoutAndIncrementalCallbacks(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	srv.execHandler = func(cmd string, stdin []byte) ([]byte, []byte, int) {
		if strings.Contains(cmd, "sleep_forever") {
			time.Sleep(1500 * time.Millisecond)
			return []byte("late"), nil, 0
		}
		return []byte("chunk1\nchunk2\n"), []byte("warn1\n"), 0
	}
	host, port := srv.addr()

	cl, err := Dial(context.Background(), Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		ExpectedHostKeyFP: srv.hostFP,
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer cl.Close()

	var mu sync.Mutex
	var gotOut, gotErr strings.Builder
	res, err := cl.ExecStream(context.Background(), "echo ok", nil, ExecStreamOptions{
		IdleTimeout: 2 * time.Second,
		OnStdout: func(s string) {
			mu.Lock()
			gotOut.WriteString(s)
			mu.Unlock()
		},
		OnStderr: func(s string) {
			mu.Lock()
			gotErr.WriteString(s)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("ExecStream normal failed: %v", err)
	}
	if !strings.Contains(gotOut.String(), "chunk1") || !strings.Contains(gotErr.String(), "warn1") {
		t.Fatalf("callbacks missed output: stdout=%q stderr=%q", gotOut.String(), gotErr.String())
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d", res.ExitCode)
	}

	// Idle timeout should abort a silent command promptly.
	start := time.Now()
	_, err = cl.ExecStream(context.Background(), "sleep_forever", nil, ExecStreamOptions{
		IdleTimeout: 180 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on idle command, got: %v", err)
	}
	if time.Since(start) > 1200*time.Millisecond {
		t.Fatalf("idle timeout took too long: %s", time.Since(start))
	}
}

func TestParseNvidiaSMICSVToleratesWarningLinesAndPickExclusions(t *testing.T) {
	raw := strings.Join([]string{
		"WARNING: infoROM is corrupted at gpu 0000:01:00.0",
		"0, NVIDIA GeForce RTX 4090, 24564, 500, 24064, 3, 42, 45.2, 450.0, 550.54, GPU-aaa, 00000000:01:00.0",
		"1, NVIDIA GeForce RTX 4090, 24564, 600, 23964, 4, 44, 48.0, 450.0, 550.54, GPU-bbb, 00000000:02:00.0",
		"2, NVIDIA GeForce RTX 4090, 24564, 22000, 2564, 95, 78, 390.0, 450.0, 550.54, GPU-ccc, 00000000:03:00.0",
	}, "\n")
	gpus, err := ParseNvidiaSMICSV(raw)
	if err != nil {
		t.Fatalf("ParseNvidiaSMICSV failed: %v", err)
	}
	if len(gpus) != 3 {
		t.Fatalf("expected 3 parsed GPUs despite warning line, got %d", len(gpus))
	}

	// Excluding GPU 0 (reserved by another session) should pick GPU 1.
	picked, err := PickFreeGPUsWithExclusions(gpus, 1, 8000, nil, map[int]bool{0: true})
	if err != nil {
		t.Fatalf("PickFreeGPUsWithExclusions failed: %v", err)
	}
	if len(picked) != 1 || picked[0] != 1 {
		t.Fatalf("expected GPU 1 after excluding reserved GPU 0, got %+v", picked)
	}

	// Strict pinned GPU 0 when reserved MUST fail without silently falling back to GPU 1!
	if strict, err := PickFreeGPUsWithExclusions(gpus, 1, 8000, []int{0}, map[int]bool{0: true}); err == nil {
		t.Fatalf("strict pinned reserved GPU must fail, got %+v", strict)
	}
}

func TestHostConnManagerSharesClientAndDeduplicatesTelemetry(t *testing.T) {
	srv := newMockSSHServer(t, "pw", nil)
	host, port := srv.addr()

	mgr := NewHostConnManager()
	defer mgr.CloseAll()

	cfg := Config{
		Host:              host,
		Port:              port,
		User:              "root",
		Password:          "pw",
		ExpectedHostKeyFP: srv.hostFP,
		KeepAliveInterval: -1,
	}
	c1, rel1, err := mgr.Acquire(context.Background(), "acc_1", cfg)
	if err != nil {
		t.Fatalf("Acquire 1 failed: %v", err)
	}
	defer rel1()
	c2, rel2, err := mgr.Acquire(context.Background(), "acc_1", cfg)
	if err != nil {
		t.Fatalf("Acquire 2 failed: %v", err)
	}
	defer rel2()
	if c1 != c2 {
		t.Fatal("expected HostConnManager to share single SSH client per host")
	}

	// Dropping connection and calling Exec concurrently should converge via CAS reconnect cleanly.
	srv.dropAllConnections()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = c1.Exec(context.Background(), "echo alive", nil)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent Exec %d after drop failed: %v", i, e)
		}
	}
}
