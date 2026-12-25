package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/colabhive/colabhive/internal/models"
)

func TestAuditBatch3_ExtractGlobalCLIFlagsPreservesSubcommandAndScriptArgs(t *testing.T) {
	// 1. `colab exec -c "print(1)"` MUST NOT swallow `-c "print(1)"`!
	g1, rest1 := extractGlobalCLIFlags([]string{"exec", "-c", "print(1)"})
	if g1.JSON {
		t.Fatalf("unexpected global JSON flag")
	}
	want1 := []string{"exec", "-c", "print(1)"}
	if !reflect.DeepEqual(rest1, want1) {
		t.Fatalf("exec -c rest=%v, want %v", rest1, want1)
	}

	// 2. `colab run --gpu G4 --shards 2 train.py --config a.yaml --strategy foo --json`
	// extracts `--shards 2` before scriptPath, and passes script flags verbatim after scriptPath!
	g2, rest2 := extractGlobalCLIFlags([]string{"run", "--gpu", "G4", "--shards", "2", "train.py", "--config", "a.yaml", "--strategy", "foo", "--json"})
	if g2.Shards != 2 || g2.Strategy != "" || g2.JSON {
		t.Fatalf("unexpected globals after scriptPath: %+v", g2)
	}
	want2 := []string{"run", "--gpu", "G4", "train.py", "--config", "a.yaml", "--strategy", "foo", "--json"}
	if !reflect.DeepEqual(rest2, want2) {
		t.Fatalf("run rest=%v, want %v", rest2, want2)
	}

	// 3. Global `-c oauth.json` BEFORE subcommand is still accepted for compat.
	_, rest3 := extractGlobalCLIFlags([]string{"-c", "oauth.json", "sessions"})
	want3 := []string{"sessions"}
	if !reflect.DeepEqual(rest3, want3) {
		t.Fatalf("pre-subcommand -c rest=%v, want %v", rest3, want3)
	}
}

func TestAuditBatch3_CLICmdExecReturnsNonZeroOnPythonError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions":
			_ = json.NewEncoder(w).Encode([]models.RuntimeSession{
				{ID: "sess_1", Name: "s1", Status: models.SessionIdle},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions/s1/exec":
			_ = json.NewEncoder(w).Encode(models.KernelExecResult{
				Status: "error",
				ExecutionError: &models.KernelExecError{
					Name:      "RuntimeError",
					Value:     "CUDA out of memory",
					Traceback: []string{"Traceback (most recent call last):", "RuntimeError: CUDA out of memory"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := RunDaemonCLI(context.Background(), "colab", []string{"--server", srv.URL, "exec", "-c", "raise RuntimeError('CUDA out of memory')"}, nil, &stdout, &stderr, VersionInfo{Version: "test"})
	if code == 0 {
		t.Fatalf("expected non-zero exit code on Python ExecutionError, got 0")
	}
	if !strings.Contains(stderr.String(), "RuntimeError: CUDA out of memory") {
		t.Fatalf("expected traceback on stderr, got: %q", stderr.String())
	}
}
