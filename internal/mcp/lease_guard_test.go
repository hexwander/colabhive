package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

// recordingLeaseRuntime records every session mutation that reaches the runtime so tests can prove a
// lease-locked session was never touched.
type recordingLeaseRuntime struct {
	*leaseAwareMockRuntime
	mu        sync.Mutex
	mutations []string
}

func (r *recordingLeaseRuntime) record(op string) {
	r.mu.Lock()
	r.mutations = append(r.mutations, op)
	r.mu.Unlock()
}

func (r *recordingLeaseRuntime) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.mutations...)
}

func (r *recordingLeaseRuntime) reset() {
	r.mu.Lock()
	r.mutations = nil
	r.mu.Unlock()
	r.releaseCalled = false
	r.grabberAndQueueMockRuntime.grabberMockRuntime.mu.Lock()
	r.grabberAndQueueMockRuntime.grabberMockRuntime.stopCalls = nil
	r.grabberAndQueueMockRuntime.grabberMockRuntime.forceStopCalls = nil
	r.grabberAndQueueMockRuntime.grabberMockRuntime.mu.Unlock()
}

func (r *recordingLeaseRuntime) ExecuteCode(_ context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	r.record("exec:" + req.SessionID)
	return &models.KernelExecResult{Session: req.SessionID, Status: "ok", Stdout: "ok\n"}, nil
}

func (r *recordingLeaseRuntime) RestartKernel(_ context.Context, id string) error {
	r.record("restart:" + id)
	return nil
}

func (r *recordingLeaseRuntime) InterruptKernel(_ context.Context, id string) error {
	r.record("interrupt:" + id)
	return nil
}

func (r *recordingLeaseRuntime) MutateCell(_ context.Context, sid string, req models.CellMutationRequest) (*models.NotebookCell, *models.KernelExecResult, error) {
	r.record("cell_" + req.Operation + ":" + sid)
	return &models.NotebookCell{CellID: firstStr(req.CellID, "cell_new")}, &models.KernelExecResult{Session: sid, Status: "ok"}, nil
}

func (r *recordingLeaseRuntime) GetCells(_ context.Context, _ string, _ bool) ([]models.NotebookCell, error) {
	return []models.NotebookCell{}, nil
}

func (r *recordingLeaseRuntime) UploadFile(_ context.Context, sid string, remotePath string, _ []byte) error {
	r.record("upload:" + sid + ":" + remotePath)
	return nil
}

func (r *recordingLeaseRuntime) DeleteFile(_ context.Context, sid string, remotePath string) error {
	r.record("rm:" + sid + ":" + remotePath)
	return nil
}

func (r *recordingLeaseRuntime) ListFiles(_ context.Context, _ string, _ string) ([]models.RemoteFileEntry, error) {
	return []models.RemoteFileEntry{}, nil
}

func (r *recordingLeaseRuntime) DownloadFile(_ context.Context, _ string, _ string) ([]byte, error) {
	return []byte("weights"), nil
}

func (r *recordingLeaseRuntime) InstallPackages(_ context.Context, sid string, _ []string, _ string) (*models.KernelExecResult, error) {
	r.record("install:" + sid)
	return &models.KernelExecResult{Session: sid, Status: "ok"}, nil
}

func newLockedSessionTestServer(t *testing.T) (*Server, *recordingLeaseRuntime) {
	t.Helper()
	exp := time.Now().UTC().Add(25 * time.Minute)
	base := newGrabberMockRuntime()
	base.sessions["sess_locked_a100"] = &models.RuntimeSession{
		ID:             "sess_locked_a100",
		Name:           "a100-shared",
		Accelerator:    models.AcceleratorA100,
		Provider:       models.ProviderColab,
		Status:         models.SessionIdle,
		LeaseHolder:    "antigravity:w1",
		LeaseTask:      "training",
		LeaseExpiresAt: &exp,
		LeaseState:     models.LeaseStateLocked,
	}
	base.sessions["sess_unleased_t4"] = &models.RuntimeSession{
		ID:          "sess_unleased_t4",
		Name:        "t4-free",
		Accelerator: models.AcceleratorT4,
		Provider:    models.ProviderColab,
		Status:      models.SessionIdle,
	}
	rt := &recordingLeaseRuntime{
		leaseAwareMockRuntime: &leaseAwareMockRuntime{
			grabberAndQueueMockRuntime: &grabberAndQueueMockRuntime{grabberMockRuntime: base},
		},
	}
	return NewServer(nil, rt, nil, nil), rt
}

// mutatingToolArgs returns minimal valid arguments for each session-mutating tool.
func mutatingToolArgs(tool, session string) map[string]any {
	args := map[string]any{"session": session}
	switch tool {
	case "execute_code", "colab_exec", "add_code_cell":
		args["code"] = "print('hi')"
	case "add_text_cell":
		args["content"] = "# notes"
	case "update_cell":
		args["cell_id"] = "cell_1"
		args["content"] = "print(2)"
	case "run_code_cell", "delete_cell":
		args["cell_id"] = "cell_1"
	case "move_cell":
		args["cell_id"] = "cell_1"
		args["new_index"] = 0
	case "colab_file_upload":
		args["remote_path"] = "/content/a.txt"
		args["content"] = "hello"
	case "colab_file_rm":
		args["remote_path"] = "/content/model.ckpt"
	case "colab_install_packages":
		args["packages"] = []any{"numpy"}
	}
	return args
}

func TestMCPCentralizedLeaseGuardRejectsAllMutatingToolsOnForeignLock(t *testing.T) {
	ctx := context.Background()
	srv, rt := newLockedSessionTestServer(t)
	orcaCtx := callContext{stickyKey: "orca-sess-2", clientName: "orca"}

	for _, tool := range sessionMutatingTools {
		fn, ok := srv.toolMap[tool]
		if !ok {
			t.Fatalf("session-mutating tool %q is not registered", tool)
		}
		rt.reset()
		res, _, err := fn(ctx, orcaCtx, mutatingToolArgs(tool, "sess_locked_a100"))
		if err != nil {
			t.Fatalf("%s: expected structured GPU_LOCKED_BY_OTHER_AGENT result, got Go error: %v", tool, err)
		}
		if res == nil || !res.IsError || len(res.Content) == 0 ||
			!strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") ||
			!strings.Contains(res.Content[0].Text, "antigravity:w1") {
			t.Fatalf("%s: expected GPU_LOCKED_BY_OTHER_AGENT referencing antigravity:w1, got %+v", tool, res)
		}
		if got := rt.recorded(); len(got) != 0 {
			t.Fatalf("%s: locked session was mutated: %v", tool, got)
		}
		if rt.releaseCalled || len(rt.grabberMockRuntime.stopCalls) != 0 || len(rt.grabberMockRuntime.forceStopCalls) != 0 {
			t.Fatalf("%s: locked session was stopped/released (release=%v stop=%v force=%v)",
				tool, rt.releaseCalled, rt.grabberMockRuntime.stopCalls, rt.grabberMockRuntime.forceStopCalls)
		}
	}
}

func TestMCPLeaseGuardColabExecKernelRestartFileRmRegression(t *testing.T) {
	ctx := context.Background()
	srv, rt := newLockedSessionTestServer(t)
	orcaCtx := callContext{stickyKey: "orca-sess-2", clientName: "orca"}

	// 1. Another agent is rejected on colab_exec / colab_kernel_restart / colab_file_rm.
	for _, tc := range []struct {
		tool string
		call func(context.Context, callContext, map[string]any) (*CallToolResult, traceSummary, error)
	}{
		{"colab_exec", srv.toolColabExec},
		{"colab_kernel_restart", srv.toolKernelRestart},
		{"colab_file_rm", srv.toolFileRemove},
	} {
		rt.reset()
		res, tr, err := tc.call(ctx, orcaCtx, mutatingToolArgs(tc.tool, "sess_locked_a100"))
		if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") {
			t.Fatalf("%s: expected lock rejection, got res=%+v err=%v", tc.tool, res, err)
		}
		if tr.sessionID != "sess_locked_a100" {
			t.Fatalf("%s: expected trace to reference locked session, got %+v", tc.tool, tr)
		}
		if got := rt.recorded(); len(got) != 0 {
			t.Fatalf("%s: locked session mutated: %v", tc.tool, got)
		}
	}

	// 2. The lease holder itself may mutate its own session.
	holderCtx := callContext{stickyKey: "ag-1", clientName: "antigravity"}
	for _, tool := range []string{"colab_exec", "colab_kernel_restart", "colab_file_rm"} {
		rt.reset()
		args := mutatingToolArgs(tool, "sess_locked_a100")
		args["lease_holder"] = "antigravity:w1"
		res, _, err := srv.toolMap[tool](ctx, holderCtx, args)
		if err != nil || (res != nil && res.IsError) {
			t.Fatalf("%s: lease holder must be allowed, got res=%+v err=%v", tool, res, err)
		}
		if got := rt.recorded(); len(got) != 1 {
			t.Fatalf("%s: expected exactly one runtime mutation for the holder, got %v", tool, got)
		}
	}

	// 3. Unleased sessions remain open to any agent.
	for _, tool := range []string{"colab_exec", "colab_kernel_restart", "colab_file_rm"} {
		rt.reset()
		res, _, err := srv.toolMap[tool](ctx, orcaCtx, mutatingToolArgs(tool, "sess_unleased_t4"))
		if err != nil || (res != nil && res.IsError) {
			t.Fatalf("%s: unleased session must be usable, got res=%+v err=%v", tool, res, err)
		}
		if got := rt.recorded(); len(got) != 1 {
			t.Fatalf("%s: expected one mutation on unleased session, got %v", tool, got)
		}
	}

	// 4. Local/admin principal (no scoped API key) may force_steal; scoped API keys may not.
	rt.reset()
	adminArgs := mutatingToolArgs("colab_kernel_restart", "sess_locked_a100")
	adminArgs["force_steal"] = true
	if res, _, err := srv.toolKernelRestart(ctx, orcaCtx, adminArgs); err != nil || (res != nil && res.IsError) {
		t.Fatalf("admin force_steal must bypass the lease, got res=%+v err=%v", res, err)
	}
	scopedCtx := callContext{stickyKey: "orca-sess-2", clientName: "orca", apiKey: &models.AgentAPIKey{ID: "key_scoped"}}
	rt.leaseAwareMockRuntime.grabberAndQueueMockRuntime.grabberMockRuntime.mu.Lock()
	rt.leaseAwareMockRuntime.grabberAndQueueMockRuntime.grabberMockRuntime.sessions["sess_locked_a100"].APIKeyID = "key_scoped"
	rt.leaseAwareMockRuntime.grabberAndQueueMockRuntime.grabberMockRuntime.mu.Unlock()
	rt.reset()
	if res, _, err := srv.toolFileRemove(ctx, scopedCtx, map[string]any{
		"session":     "sess_locked_a100",
		"remote_path": "/content/x",
		"force_steal": true,
	}); err != nil || res == nil || !res.IsError || !strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") {
		t.Fatalf("scoped API key force_steal must NOT bypass the lease, got res=%+v err=%v", res, err)
	}
	if got := rt.recorded(); len(got) != 0 {
		t.Fatalf("scoped key force_steal mutated locked session: %v", got)
	}
}

func TestMCPLeaseGuardKeepsReadOnlyToolsOpen(t *testing.T) {
	ctx := context.Background()
	srv, rt := newLockedSessionTestServer(t)
	orcaCtx := callContext{stickyKey: "orca-sess-2", clientName: "orca"}

	for _, tool := range []string{"get_cells", "colab_file_list", "colab_file_ls", "colab_file_download", "colab_session_status"} {
		args := map[string]any{"session": "sess_locked_a100", "remote_path": "/content/model.ckpt"}
		res, _, err := srv.toolMap[tool](ctx, orcaCtx, args)
		if err != nil {
			t.Fatalf("%s: read-only tool failed on locked session: %v", tool, err)
		}
		if res != nil && len(res.Content) > 0 && strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") {
			t.Fatalf("%s: read-only tool must not be lease-blocked: %s", tool, res.Content[0].Text)
		}
	}
	if got := rt.recorded(); len(got) != 0 {
		t.Fatalf("read-only tools mutated the session: %v", got)
	}
}

func TestMCPLeaseGuardStatelessOwningPrincipalBoundaries(t *testing.T) {
	ctx := context.Background()
	srv, rt := newLockedSessionTestServer(t)
	base := rt.leaseAwareMockRuntime.grabberAndQueueMockRuntime.grabberMockRuntime
	base.mu.Lock()
	base.sessions["sess_locked_a100"].APIKeyID = "key_owner"
	base.mu.Unlock()
	owner := &models.AgentAPIKey{ID: "key_owner"}

	call := func(cctx callContext, extra map[string]any) *CallToolResult {
		t.Helper()
		rt.reset()
		args := mutatingToolArgs("colab_file_rm", "sess_locked_a100")
		for k, v := range extra {
			args[k] = v
		}
		res, _, err := srv.toolFileRemove(ctx, cctx, args)
		if err != nil {
			t.Fatalf("unexpected Go error: %v", err)
		}
		return res
	}
	isLocked := func(res *CallToolResult) bool {
		return res != nil && res.IsError && len(res.Content) > 0 && strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT")
	}

	// Stateless HTTP request (no Mcp-Session-Id) sharing the owning scoped key MUST STILL be blocked
	// when another named agent ("antigravity:w1") holds an exclusive lease (prevents omitting Mcp-Session-Id
	// to bypass another agent's lock!).
	if res := call(callContext{stickyKey: "mcp-http-ephemeral1", clientName: "mcp-client", apiKey: owner, statelessHTTP: true}, nil); !isLocked(res) {
		t.Fatalf("stateless caller sharing key must NOT bypass named agent lease: %+v", res)
	}
	if got := rt.recorded(); len(got) != 0 {
		t.Fatalf("blocked stateless caller mutated named-agent session: %v", got)
	}

	// Stateless HTTP request accessing a session created by an anonymous stateless HTTP call ("mcp-client:*")
	// under the same owning key: allowed (preserves stateless HTTP tool chains like TestMCPTrustedLocalWorkspaceSecurity).
	base.mu.Lock()
	base.sessions["sess_locked_a100"].LeaseHolder = "mcp-client:12ff3742"
	base.mu.Unlock()
	if res := call(callContext{stickyKey: "mcp-http-ephemeral1b", clientName: "mcp-client", apiKey: owner, statelessHTTP: true}, nil); isLocked(res) {
		t.Fatalf("stateless owning-key caller on anonymous stateless session must not be lease-blocked: %+v", res)
	}
	if got := rt.recorded(); len(got) != 1 {
		t.Fatalf("expected stateless owner mutation to reach runtime, got %v", got)
	}
	// Restore named agent lease for remaining negative boundary assertions.
	base.mu.Lock()
	base.sessions["sess_locked_a100"].LeaseHolder = "antigravity:w1"
	base.mu.Unlock()

	// Persistent MCP session (distinct agent identity) with the same key: strictly enforced.
	if res := call(callContext{stickyKey: "mcp-http-persistent2", clientName: "orca", apiKey: owner}, nil); !isLocked(res) {
		t.Fatalf("persistent agent identity sharing the key must be lease-blocked: %+v", res)
	}
	// Stateless caller that claims a different explicit lease_holder: strictly enforced.
	if res := call(callContext{stickyKey: "mcp-http-ephemeral3", clientName: "mcp-client", apiKey: owner, statelessHTTP: true},
		map[string]any{"lease_holder": "orca:w9"}); !isLocked(res) {
		t.Fatalf("explicit foreign lease_holder must be lease-blocked: %+v", res)
	}
	// Stateless keyless/admin caller: strict (must use force_steal explicitly).
	if res := call(callContext{stickyKey: "mcp-http-ephemeral4", clientName: "mcp-client", statelessHTTP: true}, nil); !isLocked(res) {
		t.Fatalf("stateless admin caller without force_steal must be lease-blocked: %+v", res)
	}
	if got := rt.recorded(); len(got) != 0 {
		t.Fatalf("blocked callers mutated the session: %v", got)
	}
}

func TestMCPSelfLockoutPreventedWhenGrabSetsBareLeaseHolderAndExecOmitsIt(t *testing.T) {
	ctx := context.Background()
	srv, rt := newLockedSessionTestServer(t)
	base := rt.leaseAwareMockRuntime.grabberAndQueueMockRuntime.grabberMockRuntime
	base.mu.Lock()
	base.sessions["sess_locked_a100"].LeaseHolder = "explorer-w40-reason"
	base.mu.Unlock()

	// Same logical agent calling colab_exec / colab_file_upload without repeating lease_holder
	// derives "explorer-w40-reason:d1aef649" -> MUST NOT self-lock!
	sameAgentCtx := callContext{stickyKey: "mcp-http-48c082d1aef649", clientName: "explorer-w40-reason"}
	for _, tool := range []string{"colab_exec", "colab_file_upload"} {
		rt.reset()
		fn := srv.toolMap[tool]
		res, _, err := fn(ctx, sameAgentCtx, mutatingToolArgs(tool, "sess_locked_a100"))
		if err != nil {
			t.Fatalf("%s returned error: %v", tool, err)
		}
		if res != nil && res.IsError && len(res.Content) > 0 && strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") {
			t.Fatalf("%s wrongly self-locked bare lease holder: %s", tool, res.Content[0].Text)
		}
	}

	// Foreign worker MUST still be rejected with GPU_LOCKED_BY_OTHER_AGENT.
	foreignCtx := callContext{stickyKey: "mcp-http-48c082d1aef649", clientName: "explorer-w40-gen"}
	rt.reset()
	res, _, err := srv.toolMap["colab_exec"](ctx, foreignCtx, mutatingToolArgs("colab_exec", "sess_locked_a100"))
	if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") {
		t.Fatalf("expected foreign worker to remain blocked, got res=%+v err=%v", res, err)
	}
	if got := rt.recorded(); len(got) != 0 {
		t.Fatalf("blocked foreign worker mutated session: %v", got)
	}
}
