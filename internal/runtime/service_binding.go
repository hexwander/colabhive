package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

type ServiceSessionAttacher interface {
	AttachExistingSession(context.Context, string, string, string, time.Duration) (*AttachSessionResult, error)
	DetachExistingSession(context.Context, string, AttachSessionResult) error
}

func StopBoundSession(ctx context.Context, rt models.RuntimeEngine, sessionID, leaseID string) error {
	if sessionID == "" || rt == nil {
		return nil
	}
	if fenced, ok := rt.(interface {
		StopSessionIfLease(context.Context, string, string) error
	}); ok {
		return fenced.StopSessionIfLease(ctx, sessionID, leaseID)
	}
	if leaseID != "" {
		return errors.New("runtime does not support lease-fenced teardown")
	}
	return rt.StopSession(ctx, sessionID)
}

func ForceStopBoundSession(ctx context.Context, rt models.RuntimeEngine, sessionID, leaseID string) error {
	if fenced, ok := rt.(interface {
		ForceDestroySessionIfLease(context.Context, string, string) error
	}); ok {
		return fenced.ForceDestroySessionIfLease(ctx, sessionID, leaseID)
	}
	if admin, ok := rt.(interface {
		ForceDestroySession(context.Context, string) error
	}); ok && leaseID == "" {
		return admin.ForceDestroySession(ctx, sessionID)
	}
	return StopBoundSession(ctx, rt, sessionID, leaseID)
}

func DetachBoundSession(ctx context.Context, rt models.RuntimeEngine, sessionID string, attachment AttachSessionResult, envName, bootID string) error {
	sess, err := rt.GetSession(ctx, sessionID)
	if errors.Is(err, models.ErrSessionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sess == nil || sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return nil
	}
	if err := RevokeServiceBoot(ctx, rt, sessionID, attachment.LeaseID, envName, bootID); err != nil {
		return err
	}
	if attacher, ok := rt.(ServiceSessionAttacher); ok {
		return attacher.DetachExistingSession(ctx, sessionID, attachment)
	}
	return nil
}

func RenewBoundSession(ctx context.Context, rt models.RuntimeEngine, sessionID, leaseID, holder string) error {
	if renewer, ok := rt.(interface {
		RenewSessionLeaseIfMatch(context.Context, string, string, string, time.Duration) error
	}); ok && sessionID != "" && leaseID != "" {
		return renewer.RenewSessionLeaseIfMatch(ctx, sessionID, leaseID, holder, MaxLeaseTTL)
	}
	return nil
}

func RevokeServiceBoot(ctx context.Context, rt models.RuntimeEngine, sessionID, leaseID, envName, bootID string) error {
	if bootID == "" || sessionID == "" || rt == nil {
		return nil
	}
	sess, err := rt.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if leaseID != "" && sess.LeaseID != leaseID {
		return models.ErrSessionLeaseMismatch
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return nil
	}
	if sess.Status == models.SessionDraining {
		return models.ErrSessionCleanupPending
	}
	code := fmt.Sprintf(`import glob, os, signal, time
def __ch_revoke_boot():
    tag = %s.encode()
    def owned(pid):
        try:
            with open('/proc/%%d/environ' %% pid, 'rb') as env:
                return tag in env.read().split(b'\0')
        except (ProcessLookupError, FileNotFoundError, PermissionError):
            return False
    def tagged_pids():
        return [pid for pid in (int(p.split('/')[2]) for p in glob.glob('/proc/[0-9]*/environ')) if pid > 1 and pid != os.getpid() and owned(pid)]
    def revoke(pid, sig):
        try:
            if not owned(pid):
                return
            if os.getsid(pid) == pid and os.getpgid(pid) == pid:
                os.killpg(pid, sig)
            else:
                os.kill(pid, sig)
        except ProcessLookupError:
            pass
    for pid in tagged_pids():
        revoke(pid, signal.SIGTERM)
    time.sleep(0.3)
    for _ in range(5):
        pids = tagged_pids()
        if not pids:
            return
        for pid in pids:
            revoke(pid, signal.SIGKILL)
        time.sleep(0.1)
    if tagged_pids():
        raise RuntimeError('tagged service processes remain alive')
__ch_revoke_boot()
`, strconv.Quote(envName+"="+bootID))
	req := models.KernelExecRequest{
		SessionID: sessionID, Code: code, CallerName: sess.LeaseHolder,
		Silent: true, SuppressOutputBroadcast: true, IdleTimeoutSec: 10,
	}
	var result *models.KernelExecResult
	if engine, ok := rt.(*Engine); ok {
		result, err = engine.executeOnSessionInternal(ctx, sess, req, code, "", sessionExecOptions{serviceCleanup: true, expectedLeaseID: leaseID})
	} else {
		result, err = rt.ExecuteCode(ctx, req)
	}
	if err != nil {
		return err
	}
	if result == nil || result.Status == "error" {
		return errors.New("could not verify tagged service process teardown")
	}
	return nil
}
