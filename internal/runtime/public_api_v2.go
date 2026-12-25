package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/colabhive/colabhive/internal/models"
)

// errPublicAPIUnsupported signals that the account's OAuth client/project is not allowlisted
// or lacks a configured GCP Quota Project for Google Colab's beta Public API
// (`https://colaboratory.googleapis.com/v1beta/runtimes`), so provisioning seamlessly falls
// back to the hardened `/tun/m/assign` tunnel channel.
var errPublicAPIUnsupported = errors.New("colab public API v2 unsupported for this credential")

var gcpProjectIDRegexp = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

const (
	publicAPICapSupportedTTL       = 6 * time.Hour
	publicAPICapUnsupportedTTL     = 30 * time.Minute
	publicAPIMaxWaitSec            = 200 // matches googlecolab/colab-vscode WAIT_OPERATION_TIMEOUT = '200s'
	googleRPCCodePermissionDenied  = 7   // google.rpc.Code.PERMISSION_DENIED
	googleRPCCodeResourceExhausted = 8   // google.rpc.Code.RESOURCE_EXHAUSTED
	googleRPCCodeFailedPrecond     = 9   // google.rpc.Code.FAILED_PRECONDITION
	googleRPCCodeUnauthenticated   = 16  // google.rpc.Code.UNAUTHENTICATED
	colabPublicAPIServiceName      = "colaboratory.googleapis.com"
	gcpUniversalTermsURL           = "https://console.developers.google.com/terms/universal"
)

type publicAPICapEntry struct {
	supported    bool
	quotaProject string
	checkedAt    time.Time
	status       int
	detail       string
}

type publicAPIRuntimeSpec struct {
	Variant     string `json:"variant"`
	Accelerator string `json:"accelerator"`
	Shape       string `json:"shape"`
}

type publicAPIConnectionInfo struct {
	Endpoint   string `json:"endpoint"`
	ExpireTime string `json:"expireTime"`
	Token      string `json:"token"`
	URL        string `json:"url"`
}

type publicAPIRuntime struct {
	Name           string                   `json:"name,omitempty"`
	RuntimeSpec    *publicAPIRuntimeSpec    `json:"runtimeSpec,omitempty"`
	ConnectionInfo *publicAPIConnectionInfo `json:"connectionInfo,omitempty"`
	Version        string                   `json:"version,omitempty"`
}

type publicAPIListRuntimesResp struct {
	Runtimes []publicAPIRuntime `json:"runtimes"`
}

type publicAPIStatus struct {
	Code    int              `json:"code"`
	Message string           `json:"message"`
	Details []map[string]any `json:"details"`
}

type publicAPIOperation struct {
	Name     string            `json:"name"`
	Done     bool              `json:"done"`
	Error    *publicAPIStatus  `json:"error,omitempty"`
	Response *publicAPIRuntime `json:"response,omitempty"`
}

type publicAPIErrorEnvelope struct {
	Error *publicAPIStatus `json:"error,omitempty"`
}

// PublicAPIInitResult reports the outcome of one-click GCP Quota Project initialization
// for Google Colab's official v2 Public API (`https://colaboratory.googleapis.com`).
type PublicAPIInitResult struct {
	AccountID            string   `json:"account_id"`
	Email                string   `json:"email"`
	Mode                 string   `json:"mode,omitempty"` // "self" | "host_dedicated" | "host_shared" | "manual"
	HostAccountID        string   `json:"host_account_id,omitempty"`
	HostEmail            string   `json:"host_email,omitempty"`
	QuotaProject         string   `json:"quota_project"`
	ProjectCreated       bool     `json:"project_created"`
	ProjectReused        bool     `json:"project_reused"`
	APIEnabled           bool     `json:"api_enabled"`
	PublicAPISupported   bool     `json:"public_api_supported"`
	NeedsTermsAcceptance bool     `json:"needs_terms_acceptance,omitempty"`
	TermsURL             string   `json:"terms_url,omitempty"`
	HTTPStatus           int      `json:"http_status"`
	Detail               string   `json:"detail"`
	Error                string   `json:"error,omitempty"`
	Steps                []string `json:"steps"`
	Endpoint             string   `json:"endpoint"`
}

// PublicAPIShareResult reports granting `roles/serviceusage.serviceUsageConsumer` on a host
// account's GCP Quota Project (either 1-to-1 dedicated free projects or a shared project)
// to one or more target accounts and verifying each target.
type PublicAPIShareResult struct {
	HostAccountID        string                 `json:"host_account_id"`
	HostEmail            string                 `json:"host_email"`
	Mode                 string                 `json:"mode"` // "dedicated" | "shared"
	QuotaProject         string                 `json:"quota_project,omitempty"`
	IAMUpdated           bool                   `json:"iam_updated"`
	AddedMembers         []string               `json:"added_members,omitempty"`
	NeedsTermsAcceptance bool                   `json:"needs_terms_acceptance,omitempty"`
	TermsURL             string                 `json:"terms_url,omitempty"`
	Results              []*PublicAPIInitResult `json:"results"`
}

// PublicAPIBatchInitRequest configures smart pool-wide initialization for Google Colab's
// official VS Code v2 Public API (`https://colaboratory.googleapis.com/v1beta/runtimes`).
type PublicAPIBatchInitRequest struct {
	AccountIDs      []string `json:"account_ids,omitempty"`
	HostAccountID   string   `json:"host_account_id,omitempty"`
	Mode            string   `json:"mode,omitempty"` // "self_then_dedicated" (default) | "self_only" | "dedicated" | "shared"
	CustomProjectID string   `json:"custom_project_id,omitempty"`
	ForceReinit     bool     `json:"force_reinit,omitempty"`
}

// PublicAPIBatchInitResult summarizes a pool-wide v2 Public API initialization run,
// including actionable UI guidance when no account has accepted GCP Universal ToS yet.
type PublicAPIBatchInitResult struct {
	Mode              string                 `json:"mode"`
	HostAccountID     string                 `json:"host_account_id,omitempty"`
	HostEmail         string                 `json:"host_email,omitempty"`
	Total             int                    `json:"total"`
	AlreadyReady      int                    `json:"already_ready"`
	NewlyActivated    int                    `json:"newly_activated"`
	NeedsTermsCount   int                    `json:"needs_terms_count"`
	FailedCount       int                    `json:"failed_count"`
	NeedsHostGuidance bool                   `json:"needs_host_guidance"`
	TermsURL          string                 `json:"terms_url"`
	Results           []*PublicAPIInitResult `json:"results"`
}

// PublicAPIAutoInitStatus exposes the live state of background zero-click v2 Public API
// auto-detection and auto-provisioning (triggered on startup and on OAuth onboarding).
type PublicAPIAutoInitStatus struct {
	Running           bool                      `json:"running"`
	Trigger           string                    `json:"trigger,omitempty"`
	StartedAt         *time.Time                `json:"started_at,omitempty"`
	CompletedAt       *time.Time                `json:"completed_at,omitempty"`
	NeedsHostGuidance bool                      `json:"needs_host_guidance"`
	TermsURL          string                    `json:"terms_url"`
	LastError         string                    `json:"last_error,omitempty"`
	LastResult        *PublicAPIBatchInitResult `json:"last_result,omitempty"`
}

func effectiveQuotaProject(acc *models.Account) string {
	if acc != nil {
		if qp := strings.TrimSpace(acc.QuotaProject); qp != "" {
			return qp
		}
	}
	return strings.TrimSpace(os.Getenv("COLABHIVE_GCP_QUOTA_PROJECT"))
}

func setPublicAPIHeaders(req *http.Request, accessToken, quotaProject string) {
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Colab-Client-Agent", "colab-cli")
	if qp := strings.TrimSpace(quotaProject); qp != "" {
		req.Header.Set("x-goog-user-project", qp)
	}
}

func denormalizePublicAPIVariant(tier models.AcceleratorType, spec models.HardwareSpec) string {
	switch {
	case tier == models.AcceleratorCPU:
		return "VARIANT_CPU"
	case spec.Variant == models.VariantTPU:
		return "VARIANT_TPU"
	default:
		return "VARIANT_GPU"
	}
}

func denormalizePublicAPIShape(tier models.AcceleratorType, highMem bool) string {
	if models.ResolveAssignShapeParam(tier, highMem) == "hm" {
		return "SHAPE_HIGHMEM"
	}
	return "SHAPE_STANDARD"
}

func normalizePublicAPIWireShape(shape string) int {
	if strings.EqualFold(strings.TrimSpace(shape), "SHAPE_HIGHMEM") {
		return 1
	}
	return 0
}

func extractPublicAPIErrorReason(st *publicAPIStatus) string {
	if st == nil {
		return ""
	}
	for _, d := range st.Details {
		if r, ok := d["reason"].(string); ok && strings.TrimSpace(r) != "" {
			return strings.TrimSpace(r)
		}
	}
	return ""
}

func parsePublicAPIErrorStatus(httpStatus int, raw []byte, elapsed time.Duration) error {
	clean := bytes.TrimSpace(stripXSSIPrefix(raw))
	var env publicAPIErrorEnvelope
	if len(clean) > 0 && json.Unmarshal(clean, &env) == nil && env.Error != nil {
		return mapPublicAPIOperationStatus(env.Error, httpStatus, elapsed)
	}
	return &httpStatusError{
		StatusCode:    httpStatus,
		Body:          strings.TrimSpace(string(clean)),
		Elapsed:       elapsed,
		FromPublicAPI: true,
	}
}

func mapPublicAPIOperationStatus(st *publicAPIStatus, httpStatus int, elapsed time.Duration) error {
	if st == nil {
		return &httpStatusError{
			StatusCode:    httpStatus,
			Body:          "colab public API v2 operation failed",
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	}
	reason := strings.ToUpper(extractPublicAPIErrorReason(st))
	msg := strings.TrimSpace(st.Message)
	switch reason {
	case "DENYLISTED":
		return &assignOutcomeDenylistedError{
			StatusCode: httpStatus,
			Outcome:    5,
			Reason:     "DENYLISTED",
			Body:       firstNonEmpty(msg, "account blocked from accessing Colab runtimes (DENYLISTED)"),
		}
	case "TOO_MANY_ACTIVE_RUNTIMES":
		return &httpStatusError{
			StatusCode:    http.StatusPreconditionFailed,
			Body:          firstNonEmpty(msg, "TOO_MANY_ACTIVE_RUNTIMES"),
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	case "QUOTA_EXCEEDED_USAGE_TIME":
		return &httpStatusError{
			StatusCode:    http.StatusPaymentRequired,
			Body:          firstNonEmpty(msg, "QUOTA_EXCEEDED_USAGE_TIME"),
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	}
	if st.Code == googleRPCCodeUnauthenticated {
		return &httpStatusError{
			StatusCode:    http.StatusUnauthorized,
			Body:          firstNonEmpty(msg, "v2 public API unauthenticated (UNAUTHENTICATED)"),
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	}
	if st.Code == googleRPCCodePermissionDenied {
		upperMsg := strings.ToUpper(msg)
		if strings.Contains(upperMsg, "DENYLIST") {
			return &assignOutcomeDenylistedError{
				StatusCode: httpStatus,
				Outcome:    5,
				Reason:     "DENYLISTED",
				Body:       firstNonEmpty(msg, "account blocked from accessing Colab runtimes (DENYLISTED)"),
			}
		}
		return errPublicAPIUnsupported
	}
	if st.Code == googleRPCCodeResourceExhausted {
		upperMsg := strings.ToUpper(msg)
		statusCode := http.StatusTooManyRequests
		if strings.Contains(upperMsg, "CREATEASSIGNMENT") ||
			strings.Contains(upperMsg, "ASSIGNWITHRETRY") ||
			strings.Contains(upperMsg, "CAPACITY") ||
			strings.Contains(upperMsg, "UNAVAILABLE") ||
			strings.Contains(upperMsg, "ACCELERATOR") ||
			strings.Contains(upperMsg, "GPU") ||
			strings.Contains(upperMsg, "BACKEND") {
			statusCode = http.StatusServiceUnavailable
		}
		return &httpStatusError{
			StatusCode:    statusCode,
			Body:          firstNonEmpty(msg, "v2 public API resource exhausted"),
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	}
	if st.Code == googleRPCCodeFailedPrecond {
		return &httpStatusError{
			StatusCode:    http.StatusServiceUnavailable,
			Body:          firstNonEmpty(msg, "v2 public API accelerator unavailable (FAILED_PRECONDITION)"),
			Elapsed:       elapsed,
			FromPublicAPI: true,
		}
	}
	if httpStatus == http.StatusForbidden || httpStatus == http.StatusNotFound ||
		strings.Contains(strings.ToUpper(msg), "SERVICE_DISABLED") ||
		strings.Contains(strings.ToUpper(msg), "API HAS NOT BEEN USED") ||
		strings.Contains(reason, "SERVICE_DISABLED") {
		return errPublicAPIUnsupported
	}
	code := httpStatus
	if code <= 0 || (code >= 200 && code < 300) {
		code = http.StatusServiceUnavailable
	}
	return &httpStatusError{
		StatusCode:    code,
		Body:          firstNonEmpty(msg, fmt.Sprintf("colab public API v2 rpc error code=%d reason=%s", st.Code, reason)),
		Elapsed:       elapsed,
		FromPublicAPI: true,
	}
}

func (e *Engine) getCachedPublicAPICap(accountID, quotaProject string, now time.Time) (supported bool, known bool) {
	if e == nil || strings.TrimSpace(accountID) == "" {
		return false, false
	}
	quotaProject = strings.TrimSpace(quotaProject)
	e.grabMu.Lock()
	defer e.grabMu.Unlock()
	if e.publicAPICap == nil {
		return false, false
	}
	ent, ok := e.publicAPICap[accountID]
	if !ok {
		return false, false
	}
	if ent.quotaProject != quotaProject {
		return false, false
	}
	ttl := publicAPICapUnsupportedTTL
	if ent.supported {
		ttl = publicAPICapSupportedTTL
	}
	if now.Sub(ent.checkedAt) > ttl {
		return false, false
	}
	return ent.supported, true
}

func (e *Engine) setCachedPublicAPICap(accountID, quotaProject string, supported bool, status int, detail string, now time.Time) {
	if e == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	e.grabMu.Lock()
	if e.publicAPICap == nil {
		e.publicAPICap = make(map[string]publicAPICapEntry)
	}
	e.publicAPICap[accountID] = publicAPICapEntry{
		supported:    supported,
		quotaProject: strings.TrimSpace(quotaProject),
		checkedAt:    now,
		status:       status,
		detail:       detail,
	}
	e.grabMu.Unlock()
}

func (e *Engine) persistAccountPublicAPIState(ctx context.Context, accountID, quotaProject string, updateSupported bool, supported bool) {
	if e == nil || e.st == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	e.localAcctMu.Lock()
	defer e.localAcctMu.Unlock()
	stored, err := e.st.GetAccount(ctx, accountID)
	if err != nil || stored == nil {
		return
	}
	changed := false
	if qp := strings.TrimSpace(quotaProject); qp != "" && stored.QuotaProject != qp {
		stored.QuotaProject = qp
		changed = true
	}
	if updateSupported && stored.PublicAPISupported != supported {
		stored.PublicAPISupported = supported
		changed = true
	}
	if changed {
		stored.UpdatedAt = time.Now().UTC()
		_ = e.st.SaveAccount(ctx, stored)
	}
}

// probePublicAPISupport performs at most one cached, read-only `GET /v1beta/runtimes` check
// per account to detect whether its OAuth client + Quota Project can call Google Colab's
// official v2 Public API (`https://colaboratory.googleapis.com`, the async Long-Running
// Operation protocol used by `googlecolab/colab-vscode` and `colab-cli 1.0`).
// Never triggers a runtime allocation or anti-abuse penalty.
func (e *Engine) probePublicAPISupport(
	ctx context.Context,
	acc *models.Account,
	client *http.Client,
	accessToken string,
) bool {
	if e == nil || acc == nil || client == nil || strings.TrimSpace(accessToken) == "" {
		return false
	}
	base := strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/")
	if base == "" {
		return false
	}
	quotaProject := effectiveQuotaProject(acc)
	now := time.Now().UTC()
	if supported, known := e.getCachedPublicAPICap(acc.ID, quotaProject, now); known {
		return supported
	}

	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/v1beta/runtimes", nil)
	if err != nil {
		return false
	}
	setPublicAPIHeaders(req, accessToken, quotaProject)

	resp, err := client.Do(req)
	if err != nil {
		// Transient transport error: do NOT poison cache for 30m.
		return false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		clean := bytes.TrimSpace(stripXSSIPrefix(raw))
		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		var parsed map[string]any
		if len(clean) > 0 && strings.Contains(ct, "json") && json.Unmarshal(clean, &parsed) == nil && parsed != nil {
			e.setCachedPublicAPICap(acc.ID, quotaProject, true, resp.StatusCode, "v1beta/runtimes ready", now)
			return true
		}
		e.setCachedPublicAPICap(acc.ID, quotaProject, false, resp.StatusCode, "non-JSON or empty /v1beta/runtimes response", now)
		return false
	}
	// Cache 401/403/404 as unsupported so subsequent grabs don't waste an extra RTT.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		e.setCachedPublicAPICap(acc.ID, quotaProject, false, resp.StatusCode, sanitizeHTTPStatusBody(resp.StatusCode, string(raw)), now)
	}
	return false
}

// CheckPublicAPIAccess runs a single read-only probe against `GET /v1beta/runtimes` for diagnostics.
func (e *Engine) CheckPublicAPIAccess(ctx context.Context, accountID string) (bool, int, string, string) {
	if e == nil || strings.TrimSpace(accountID) == "" {
		return false, 0, "account_id required", ""
	}
	acc := e.lookupAccountBestEffort(ctx, accountID)
	if acc == nil {
		return false, 0, "account not found", ""
	}
	quotaProject := effectiveQuotaProject(acc)
	tok, proxyURL, err := e.acquireCredentials(ctx, acc)
	if err != nil || tok == "" {
		return false, 0, fmt.Sprintf("credential unavailable: %v", err), quotaProject
	}
	hc, _, err := e.buildClientAndDialer(proxyURL)
	if err != nil {
		return false, 0, fmt.Sprintf("http client error: %v", err), quotaProject
	}
	// Clear cache so explicit diagnostics always return fresh live status.
	e.grabMu.Lock()
	if e.publicAPICap != nil {
		delete(e.publicAPICap, acc.ID)
	}
	e.grabMu.Unlock()
	ok := e.probePublicAPISupport(ctx, acc, hc, tok)
	e.grabMu.Lock()
	ent := e.publicAPICap[acc.ID]
	e.grabMu.Unlock()
	if ok && !acc.PublicAPISupported {
		e.persistAccountPublicAPIState(ctx, acc.ID, quotaProject, true, true)
	}
	return ok, ent.status, ent.detail, quotaProject
}

// ============================================================================
// One-Click GCP Quota Project Auto-Initializer (Zero gcloud / Zero Browser!)
// ============================================================================

type gcpProjectWire struct {
	ProjectID      string `json:"projectId"`
	Name           string `json:"name"`
	LifecycleState string `json:"lifecycleState"`
}

type gcpListProjectsResp struct {
	Projects []gcpProjectWire `json:"projects"`
}

type gcpOperationWire struct {
	Name  string           `json:"name"`
	Done  bool             `json:"done"`
	Error *publicAPIStatus `json:"error,omitempty"`
}

type gcpServiceWire struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

func extractGoogleErrorSummary(httpStatus int, raw []byte) string {
	clean := bytes.TrimSpace(stripXSSIPrefix(raw))
	var env publicAPIErrorEnvelope
	if len(clean) > 0 && json.Unmarshal(clean, &env) == nil && env.Error != nil && strings.TrimSpace(env.Error.Message) != "" {
		return fmt.Sprintf("HTTP %d: %s", httpStatus, strings.TrimSpace(env.Error.Message))
	}
	return fmt.Sprintf("HTTP %d: %s", httpStatus, sanitizeHTTPStatusBody(httpStatus, string(clean)))
}

func (e *Engine) listActiveGCPProjects(ctx context.Context, client *http.Client, accessToken string) ([]gcpProjectWire, error) {
	crmBase := strings.TrimRight(strings.TrimSpace(e.opts.CloudResourceManagerBaseURL), "/")
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, crmBase+"/v1/projects?filter=lifecycleState:ACTIVE", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New(extractGoogleErrorSummary(resp.StatusCode, raw))
	}
	var parsed gcpListProjectsResp
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("decode GCP projects list: %w", err)
		}
	}
	out := make([]gcpProjectWire, 0, len(parsed.Projects))
	for _, p := range parsed.Projects {
		if strings.TrimSpace(p.ProjectID) == "" {
			continue
		}
		if p.LifecycleState == "" || strings.EqualFold(p.LifecycleState, "ACTIVE") {
			out = append(out, p)
		}
	}
	return out, nil
}

func (e *Engine) pollGCPOperation(ctx context.Context, client *http.Client, accessToken, baseURL, opName, quotaProject string, maxWait time.Duration) error {
	opPath := strings.TrimLeft(strings.TrimSpace(opName), "/")
	if opPath == "" {
		return nil
	}
	if maxWait <= 0 {
		maxWait = 60 * time.Second
	}
	deadline := time.Now().Add(maxWait)
	pollInterval := 1500 * time.Millisecond
	if strings.Contains(baseURL, "127.0.0.1") || strings.Contains(baseURL, "localhost") {
		pollInterval = 25 * time.Millisecond
	}

	for {
		reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		pollURL := strings.TrimRight(baseURL, "/") + "/v1/" + opPath
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, pollURL, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "application/json")
		if strings.TrimSpace(quotaProject) != "" {
			req.Header.Set("x-goog-user-project", strings.TrimSpace(quotaProject))
		}
		resp, err := client.Do(req)
		cancel()
		if err != nil {
			return err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return errors.New(extractGoogleErrorSummary(resp.StatusCode, raw))
		}
		var op gcpOperationWire
		if err := json.Unmarshal(raw, &op); err != nil {
			return fmt.Errorf("decode GCP operation %s: %w", opPath, err)
		}
		if op.Error != nil {
			return fmt.Errorf("GCP operation %s failed (code %d): %s", opPath, op.Error.Code, op.Error.Message)
		}
		if op.Done {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("GCP operation %s timed out after %s", opPath, maxWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (e *Engine) createGCPProject(ctx context.Context, client *http.Client, accessToken, projectID, displayName string) error {
	crmBase := strings.TrimRight(strings.TrimSpace(e.opts.CloudResourceManagerBaseURL), "/")
	body, err := json.Marshal(map[string]string{
		"projectId": projectID,
		"name":      displayName,
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, crmBase+"/v1/projects", bytes.NewReader(body))
	if err != nil {
		cancel()
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	cancel()
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New(extractGoogleErrorSummary(resp.StatusCode, raw))
	}
	var op gcpOperationWire
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &op) == nil {
		if op.Error != nil {
			return fmt.Errorf("create GCP project failed (code %d): %s", op.Error.Code, op.Error.Message)
		}
		if !op.Done && strings.TrimSpace(op.Name) != "" {
			return e.pollGCPOperation(ctx, client, accessToken, crmBase, op.Name, "", 60*time.Second)
		}
	}
	return nil
}

func (e *Engine) ensureGCPServiceEnabled(ctx context.Context, client *http.Client, accessToken, projectID, serviceName string) (alreadyEnabled bool, err error) {
	suBase := strings.TrimRight(strings.TrimSpace(e.opts.ServiceUsageBaseURL), "/")
	svcURL := fmt.Sprintf("%s/v1/projects/%s/services/%s", suBase, url.PathEscape(projectID), url.PathEscape(serviceName))

	// 1. Check current state first (read-only).
	checkOnce := func(withQuotaHeader bool) (int, []byte, error) {
		reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodGet, svcURL, nil)
		if rErr != nil {
			return 0, nil, rErr
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "application/json")
		if withQuotaHeader {
			req.Header.Set("x-goog-user-project", projectID)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return 0, nil, doErr
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return resp.StatusCode, raw, nil
	}

	useQuotaHeader := true
	st, raw, cErr := checkOnce(true)
	if cErr == nil && st == http.StatusForbidden && strings.Contains(strings.ToLower(string(raw)), "serviceusage.googleapis.com") {
		useQuotaHeader = false
		st, raw, cErr = checkOnce(false)
	}
	if cErr == nil && st == http.StatusOK {
		var svc gcpServiceWire
		if json.Unmarshal(raw, &svc) == nil && strings.EqualFold(strings.TrimSpace(svc.State), "ENABLED") {
			return true, nil
		}
	}

	// 2. Enable the service via Service Usage v1.
	enableOnce := func(withQuotaHeader bool) (int, []byte, error) {
		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodPost, svcURL+":enable", bytes.NewReader([]byte(`{}`)))
		if rErr != nil {
			return 0, nil, rErr
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if withQuotaHeader {
			req.Header.Set("x-goog-user-project", projectID)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return 0, nil, doErr
		}
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return resp.StatusCode, rawBody, nil
	}

	eStatus, eRaw, eErr := enableOnce(useQuotaHeader)
	if eErr != nil {
		return false, eErr
	}
	if eStatus == http.StatusForbidden && useQuotaHeader && strings.Contains(strings.ToLower(string(eRaw)), "serviceusage.googleapis.com") {
		useQuotaHeader = false
		eStatus, eRaw, eErr = enableOnce(false)
		if eErr != nil {
			return false, eErr
		}
	}
	if eStatus < 200 || eStatus >= 300 {
		return false, errors.New(extractGoogleErrorSummary(eStatus, eRaw))
	}
	var op gcpOperationWire
	if len(bytes.TrimSpace(eRaw)) > 0 && json.Unmarshal(eRaw, &op) == nil {
		if op.Error != nil {
			return false, fmt.Errorf("enable %s failed (code %d): %s", serviceName, op.Error.Code, op.Error.Message)
		}
		if !op.Done && strings.TrimSpace(op.Name) != "" {
			qp := ""
			if useQuotaHeader {
				qp = projectID
			}
			if pErr := e.pollGCPOperation(ctx, client, accessToken, suBase, op.Name, qp, 60*time.Second); pErr != nil {
				return false, pErr
			}
		}
	}
	return false, nil
}

// InitPublicAPIForAccount binds (or auto-creates) a free GCP Quota Project with
// `colaboratory.googleapis.com` enabled for the account, persists `quota_project` in SQLite,
// and verifies live access to Google Colab's official v2 Public API (`GET /v1beta/runtimes`).
//
// - When `existingProjectID` is empty, it uses the account's existing `cloud-platform` OAuth token
//   to reuse an existing `colabhive-public-api-*` / `colab-cli-public-api-*` project or create a
//   free dedicated project (no billing account, no browser login, no gcloud CLI required!).
// - When `existingProjectID` is provided, it binds that project (including a shared GCP project
//   where contributor accounts hold `roles/serviceusage.serviceUsageConsumer`), best-effort enables
//   `colaboratory.googleapis.com`, and verifies `GET /v1beta/runtimes`.
func (e *Engine) publicAPIAccountMutex(accountID string) *sync.Mutex {
	e.publicAPIAccLocksMu.Lock()
	defer e.publicAPIAccLocksMu.Unlock()
	if e.publicAPIAccLocks == nil {
		e.publicAPIAccLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := e.publicAPIAccLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		e.publicAPIAccLocks[accountID] = mu
	}
	return mu
}

func (e *Engine) InitPublicAPIForAccount(ctx context.Context, accountID string, existingProjectID string) (*PublicAPIInitResult, error) {
	accountID = strings.TrimSpace(accountID)
	if e == nil || accountID == "" {
		return nil, errors.New("account_id required")
	}
	existingProjectID = strings.ToLower(strings.TrimSpace(existingProjectID))
	if existingProjectID != "" && !gcpProjectIDRegexp.MatchString(existingProjectID) {
		return nil, fmt.Errorf("invalid GCP project_id %q (must be 6-30 lowercase letters, digits, or hyphens)", existingProjectID)
	}

	// Singleflight per account so concurrent manual API calls, host delegation, and
	// startup/OAuth background auto-init never race to create duplicate GCP projects.
	accMu := e.publicAPIAccountMutex(accountID)
	accMu.Lock()
	defer accMu.Unlock()

	acc := e.lookupAccountBestEffort(ctx, accountID)
	if acc == nil {
		return nil, fmt.Errorf("account %s not found", accountID)
	}

	tok, proxyURL, err := e.acquireCredentials(ctx, acc)
	if err != nil || tok == "" {
		return nil, fmt.Errorf("failed to acquire OAuth token for %s: %w", acc.Email, err)
	}
	hc, _, err := e.buildClientAndDialer(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP client: %w", err)
	}

	res := &PublicAPIInitResult{
		AccountID: acc.ID,
		Email:     acc.Email,
		Endpoint:  strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/") + "/v1beta/runtimes",
		Steps:     make([]string, 0, 6),
	}

	projectID := existingProjectID
	explicitProject := existingProjectID != ""
	if projectID != "" {
		res.ProjectReused = true
		res.Steps = append(res.Steps, fmt.Sprintf("Using specified GCP quota project %q", projectID))
	} else if savedQP := strings.TrimSpace(acc.QuotaProject); savedQP != "" {
		projectID = savedQP
		res.ProjectReused = true
		res.Steps = append(res.Steps, fmt.Sprintf("Reusing saved GCP quota project %q", projectID))
	} else {
		projects, listErr := e.listActiveGCPProjects(ctx, hc, tok)
		if listErr != nil {
			return nil, fmt.Errorf("failed to list GCP projects for %s (%v); if this contributor token lacks cloud-platform scope or GCP ToS is unaccepted, pass {\"project_id\":\"<shared-free-gcp-project>\"} with roles/serviceusage.serviceUsageConsumer", acc.Email, listErr)
		}
		for _, p := range projects {
			pid := strings.ToLower(strings.TrimSpace(p.ProjectID))
			if strings.HasPrefix(pid, "colabhive-public-api-") || strings.HasPrefix(pid, "colab-cli-public-api-") || strings.HasPrefix(pid, "colab-public-api-") {
				projectID = p.ProjectID
				res.ProjectReused = true
				res.Steps = append(res.Steps, fmt.Sprintf("Reusing existing Colab Public API project %q", projectID))
				break
			}
		}
		if projectID == "" {
			candidateID := "colabhive-public-api-" + strings.ToLower(uuid.NewString()[:8])
			if createErr := e.createGCPProject(ctx, hc, tok, candidateID, "ColabHive Public API"); createErr == nil {
				projectID = candidateID
				res.ProjectCreated = true
				res.Steps = append(res.Steps, fmt.Sprintf("Created free GCP quota project %q", projectID))
			} else {
				// Never silently mutate an arbitrary pre-existing user GCP project (`projects[0]`):
				// if creating a dedicated ColabHive project failed, surface the error and let the
				// user explicitly pass `project_id` or delegate via a ToS-accepted host account.
				if isGCPUniversalTermsError(createErr) {
					res.NeedsTermsAcceptance = true
					res.TermsURL = gcpUniversalTermsURL
				}
				res.Error = createErr.Error()
				return res, fmt.Errorf("failed to create dedicated ColabHive GCP quota project %q (%w); pass {\"project_id\":\"<existing-gcp-project>\"} explicitly if you want to reuse a non-ColabHive project", candidateID, createErr)
			}
		}
	}
	res.QuotaProject = projectID

	// Step 2: Ensure `colaboratory.googleapis.com` is enabled on projectID.
	alreadyEnabled, enableErr := e.ensureGCPServiceEnabled(ctx, hc, tok, projectID, colabPublicAPIServiceName)
	if enableErr != nil {
		if isGCPUniversalTermsError(enableErr) {
			res.NeedsTermsAcceptance = true
			res.TermsURL = gcpUniversalTermsURL
		}
		if explicitProject {
			// For shared contributor quota projects, the user may only hold `serviceUsageConsumer`
			// while the project owner already enabled `colaboratory.googleapis.com`.
			res.Steps = append(res.Steps, fmt.Sprintf("Skipped Service Usage enable on shared project (%v); proceeding to live probe", enableErr))
		} else {
			// Persist newly created project ID so retries don't create duplicate GCP projects.
			if res.ProjectCreated {
				e.persistAccountPublicAPIState(ctx, acc.ID, projectID, false, false)
			}
			res.Error = enableErr.Error()
			return res, fmt.Errorf("failed to enable %s on project %q: %w", colabPublicAPIServiceName, projectID, enableErr)
		}
	} else {
		res.APIEnabled = true
		if alreadyEnabled {
			res.Steps = append(res.Steps, fmt.Sprintf("Confirmed %s already ENABLED on %q", colabPublicAPIServiceName, projectID))
		} else {
			res.Steps = append(res.Steps, fmt.Sprintf("Enabled %s on %q", colabPublicAPIServiceName, projectID))
		}
	}

	// Step 3: Verify live `GET /v1beta/runtimes` with `x-goog-user-project: <projectID>`.
	// Newly created GCP projects and fresh IAM `serviceUsageConsumer` bindings typically take
	// 30-75s to propagate across Google's service control plane.
	probeAcc := *acc
	probeAcc.QuotaProject = projectID
	retryDelays := []time.Duration{0, 4 * time.Second, 6 * time.Second, 10 * time.Second, 15 * time.Second, 20 * time.Second, 20 * time.Second}
	if strings.Contains(e.opts.PublicAPIBaseURL, "127.0.0.1") || strings.Contains(e.opts.PublicAPIBaseURL, "localhost") {
		retryDelays = []time.Duration{0, 20 * time.Millisecond, 20 * time.Millisecond}
	}
	maxAttempts := 1
	if res.ProjectCreated || (res.APIEnabled && !alreadyEnabled) || explicitProject {
		maxAttempts = len(retryDelays)
	}

	var ok bool
	var ent publicAPICapEntry
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(retryDelays[attempt]):
			}
		}
		e.grabMu.Lock()
		if e.publicAPICap != nil {
			delete(e.publicAPICap, acc.ID)
		}
		e.grabMu.Unlock()

		ok = e.probePublicAPISupport(ctx, &probeAcc, hc, tok)
		e.grabMu.Lock()
		ent = e.publicAPICap[acc.ID]
		e.grabMu.Unlock()
		if ok {
			break
		}
		lowDetail := strings.ToLower(ent.detail)
		transient403 := ent.status == http.StatusForbidden && (strings.Contains(lowDetail, "disabled") ||
			strings.Contains(lowDetail, "not been used") ||
			strings.Contains(lowDetail, "permission_denied") ||
			strings.Contains(lowDetail, "serviceusageconsumer") ||
			strings.Contains(lowDetail, "required permission to use project"))
		if !transient403 {
			break
		}
	}

	res.PublicAPISupported = ok
	res.HTTPStatus = ent.status
	res.Detail = ent.detail
	if res.Mode == "" {
		if explicitProject {
			res.Mode = "manual"
		} else {
			res.Mode = "self"
		}
	}

	if ok || res.ProjectCreated || res.APIEnabled {
		e.persistAccountPublicAPIState(ctx, acc.ID, projectID, true, ok)
	}
	if ok {
		res.Steps = append(res.Steps, fmt.Sprintf("Verified GET /v1beta/runtimes HTTP %d OK with x-goog-user-project=%s", ent.status, projectID))
	} else {
		res.Steps = append(res.Steps, fmt.Sprintf("Probe GET /v1beta/runtimes returned HTTP %d: %s", ent.status, ent.detail))
	}
	return res, nil
}

const gcpRoleServiceUsageConsumer = "roles/serviceusage.serviceUsageConsumer"

func (e *Engine) grantServiceUsageConsumerIAM(
	ctx context.Context,
	client *http.Client,
	hostAccessToken string,
	projectID string,
	targetEmails []string,
) (iamUpdated bool, addedMembers []string, err error) {
	crmBase := strings.TrimRight(strings.TrimSpace(e.opts.CloudResourceManagerBaseURL), "/")
	getURL := fmt.Sprintf("%s/v1/projects/%s:getIamPolicy", crmBase, url.PathEscape(projectID))

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	getReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, getURL, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		cancel()
		return false, nil, err
	}
	getReq.Header.Set("Authorization", "Bearer "+hostAccessToken)
	getReq.Header.Set("Content-Type", "application/json")
	getReq.Header.Set("Accept", "application/json")

	getResp, err := client.Do(getReq)
	cancel()
	if err != nil {
		return false, nil, err
	}
	getRaw, _ := io.ReadAll(io.LimitReader(getResp.Body, 2<<20))
	_ = getResp.Body.Close()
	if getResp.StatusCode < 200 || getResp.StatusCode >= 300 {
		return false, nil, fmt.Errorf("getIamPolicy(%s): %s", projectID, extractGoogleErrorSummary(getResp.StatusCode, getRaw))
	}

	var policy map[string]any
	if err := json.Unmarshal(getRaw, &policy); err != nil {
		return false, nil, fmt.Errorf("decode IAM policy: %w", err)
	}
	if policy == nil {
		policy = make(map[string]any)
	}

	rawBindings, _ := policy["bindings"].([]any)
	targetIdx := -1
	existingMembers := make(map[string]bool)
	for idx, item := range rawBindings {
		b, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := b["role"].(string)
		if role != gcpRoleServiceUsageConsumer {
			continue
		}
		if _, hasCond := b["condition"]; hasCond {
			continue
		}
		targetIdx = idx
		if ms, ok := b["members"].([]any); ok {
			for _, m := range ms {
				if s, ok := m.(string); ok {
					existingMembers[strings.ToLower(strings.TrimSpace(s))] = true
				}
			}
		}
		break
	}

	toAdd := make([]string, 0, len(targetEmails))
	for _, em := range targetEmails {
		em = strings.ToLower(strings.TrimSpace(em))
		if em == "" {
			continue
		}
		member := "user:" + em
		if existingMembers[member] {
			continue
		}
		existingMembers[member] = true
		toAdd = append(toAdd, member)
	}
	if len(toAdd) == 0 {
		return false, nil, nil
	}

	if targetIdx >= 0 {
		b := rawBindings[targetIdx].(map[string]any)
		ms, _ := b["members"].([]any)
		for _, m := range toAdd {
			ms = append(ms, m)
		}
		b["members"] = ms
		rawBindings[targetIdx] = b
	} else {
		ms := make([]any, 0, len(toAdd))
		for _, m := range toAdd {
			ms = append(ms, m)
		}
		rawBindings = append(rawBindings, map[string]any{
			"role":    gcpRoleServiceUsageConsumer,
			"members": ms,
		})
	}
	policy["bindings"] = rawBindings

	setBody, err := json.Marshal(map[string]any{"policy": policy})
	if err != nil {
		return false, nil, err
	}
	setURL := fmt.Sprintf("%s/v1/projects/%s:setIamPolicy", crmBase, url.PathEscape(projectID))
	setCtx, setCancel := context.WithTimeout(ctx, 15*time.Second)
	setReq, err := http.NewRequestWithContext(setCtx, http.MethodPost, setURL, bytes.NewReader(setBody))
	if err != nil {
		setCancel()
		return false, nil, err
	}
	setReq.Header.Set("Authorization", "Bearer "+hostAccessToken)
	setReq.Header.Set("Content-Type", "application/json")
	setReq.Header.Set("Accept", "application/json")

	setResp, err := client.Do(setReq)
	setCancel()
	if err != nil {
		return false, nil, err
	}
	setRaw, _ := io.ReadAll(io.LimitReader(setResp.Body, 2<<20))
	_ = setResp.Body.Close()
	if setResp.StatusCode < 200 || setResp.StatusCode >= 300 {
		return false, nil, fmt.Errorf("setIamPolicy(%s): %s", projectID, extractGoogleErrorSummary(setResp.StatusCode, setRaw))
	}
	return true, toAdd, nil
}

func isGCPUniversalTermsError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "terms of service") ||
		strings.Contains(low, "terms/universal") ||
		strings.Contains(low, "ureq_tos_not_accepted")
}

func dedicatedSlotProjectPrefix(accountID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(accountID)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	slug := b.String()
	if len(slug) > 8 {
		slug = slug[len(slug)-8:]
	}
	if slug == "" {
		slug = "acct0000"
	}
	return "colabhive-slot-" + slug + "-"
}

// SharePublicAPIQuotaProject grants `roles/serviceusage.serviceUsageConsumer` on the host account's
// initialized GCP Quota Project to the specified target accounts (shared mode), then verifies each target.
func (e *Engine) SharePublicAPIQuotaProject(ctx context.Context, hostAccountID string, targetAccountIDs []string) (*PublicAPIShareResult, error) {
	return e.SharePublicAPIQuotaProjectWithMode(ctx, hostAccountID, targetAccountIDs, "shared")
}

// SharePublicAPIQuotaProjectWithMode unlocks v2 Public API for OAuth-only target accounts using a
// ToS-accepted host account (which may be a paused FREE Gmail account dedicated solely to quota hosting).
//
//   - mode == "dedicated" (recommended): creates/reuses ONE separate free GCP project per target account
//     under the host (`colabhive-slot-<8hex>-<4hex>`), enables `colaboratory.googleapis.com`, and grants
//     `roles/serviceusage.serviceUsageConsumer` ONLY to that single target (zero cross-target IAM sharing!).
//     If the host hits Google's free GCP project quota limit, it gracefully falls back to the host's shared project.
//   - mode == "shared": reuses the host's single initialized `quota_project` and grants `serviceUsageConsumer`
//     to all target accounts in one `setIamPolicy` call.
func (e *Engine) SharePublicAPIQuotaProjectWithMode(ctx context.Context, hostAccountID string, targetAccountIDs []string, mode string) (*PublicAPIShareResult, error) {
	if e == nil || strings.TrimSpace(hostAccountID) == "" {
		return nil, errors.New("host account_id required")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "shared"
	}
	if mode != "shared" && mode != "dedicated" {
		return nil, fmt.Errorf("invalid share mode %q (expected \"dedicated\" or \"shared\")", mode)
	}
	hostAcc := e.lookupAccountBestEffort(ctx, hostAccountID)
	if hostAcc == nil {
		return nil, fmt.Errorf("host account %s not found", hostAccountID)
	}
	if len(targetAccountIDs) == 0 {
		return nil, errors.New("at least one target_account_id is required")
	}

	hostTok, hostProxy, err := e.acquireCredentials(ctx, hostAcc)
	if err != nil || hostTok == "" {
		return nil, fmt.Errorf("failed to acquire host OAuth token for %s: %w", hostAcc.Email, err)
	}
	hostHC, _, err := e.buildClientAndDialer(hostProxy)
	if err != nil {
		return nil, fmt.Errorf("failed to build host HTTP client: %w", err)
	}

	targets := make([]*models.Account, 0, len(targetAccountIDs))
	emails := make([]string, 0, len(targetAccountIDs))
	seenID := make(map[string]bool)
	for _, tid := range targetAccountIDs {
		tid = strings.TrimSpace(tid)
		if tid == "" || tid == hostAcc.ID || seenID[tid] {
			continue
		}
		seenID[tid] = true
		ta := e.lookupAccountBestEffort(ctx, tid)
		if ta == nil {
			return nil, fmt.Errorf("target account %s not found", tid)
		}
		if strings.TrimSpace(ta.Email) == "" {
			return nil, fmt.Errorf("target account %s has empty email", tid)
		}
		targets = append(targets, ta)
		emails = append(emails, ta.Email)
	}
	if len(targets) == 0 {
		return nil, errors.New("no valid target accounts to share with")
	}

	out := &PublicAPIShareResult{
		HostAccountID: hostAcc.ID,
		HostEmail:     hostAcc.Email,
		Mode:          mode,
		QuotaProject:  strings.TrimSpace(hostAcc.QuotaProject),
		Results:       make([]*PublicAPIInitResult, len(targets)),
	}

	type targetPlan struct {
		idx         int
		acc         *models.Account
		projectID   string
		resultMode  string
		created     bool
		prepSteps   []string
		prepErr     error
		needsHostTS bool
	}
	plans := make([]targetPlan, len(targets))

	if mode == "shared" {
		projectID := strings.TrimSpace(hostAcc.QuotaProject)
		if projectID == "" {
			hostInit, hErr := e.InitPublicAPIForAccount(ctx, hostAcc.ID, "")
			if hErr != nil {
				if (hostInit != nil && hostInit.NeedsTermsAcceptance) || isGCPUniversalTermsError(hErr) {
					out.NeedsTermsAcceptance = true
					out.TermsURL = gcpUniversalTermsURL
				}
				return out, fmt.Errorf("host account %s has no initialized quota_project and auto-init failed: %w", hostAcc.Email, hErr)
			}
			projectID = strings.TrimSpace(hostInit.QuotaProject)
			out.QuotaProject = projectID
		}
		iamUpdated, addedMembers, iamErr := e.grantServiceUsageConsumerIAM(ctx, hostHC, hostTok, projectID, emails)
		if iamErr != nil {
			return out, iamErr
		}
		out.IAMUpdated = iamUpdated
		out.AddedMembers = addedMembers
		for i, ta := range targets {
			plans[i] = targetPlan{
				idx:        i,
				acc:        ta,
				projectID:  projectID,
				resultMode: "host_shared",
				prepSteps:  []string{fmt.Sprintf("Granted serviceUsageConsumer on shared project %q via host %s", projectID, hostAcc.Email)},
			}
		}
	} else {
		// Dedicated 1-to-1 mode: Phase 1 prepares one isolated project per target sequentially on host.
		hostProjects, _ := e.listActiveGCPProjects(ctx, hostHC, hostTok)
		existingByPrefix := make(map[string]string, len(hostProjects))
		for _, p := range hostProjects {
			pid := strings.ToLower(strings.TrimSpace(p.ProjectID))
			if strings.HasPrefix(pid, "colabhive-slot-") {
				parts := strings.Split(pid, "-")
				if len(parts) >= 4 {
					existingByPrefix["colabhive-slot-"+parts[2]+"-"] = p.ProjectID
				}
			}
		}
		sharedFallbackProject := strings.TrimSpace(hostAcc.QuotaProject)

		for i, ta := range targets {
			plan := targetPlan{
				idx:        i,
				acc:        ta,
				resultMode: "host_dedicated",
			}
			prefix := dedicatedSlotProjectPrefix(ta.ID)
			pid := existingByPrefix[prefix]
			if pid != "" {
				plan.projectID = pid
				plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Reusing dedicated 1-to-1 project %q hosted by %s", pid, hostAcc.Email))
			} else {
				candidateID := prefix + strings.ToLower(uuid.NewString()[:4])
				if cErr := e.createGCPProject(ctx, hostHC, hostTok, candidateID, "ColabHive Dedicated Slot"); cErr == nil {
					plan.projectID = candidateID
					plan.created = true
					existingByPrefix[prefix] = candidateID
					plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Created dedicated 1-to-1 free project %q hosted by %s", candidateID, hostAcc.Email))
				} else {
					// If host hit its free GCP project quota limit, fall back cleanly to host's shared project.
					if sharedFallbackProject == "" {
						if hostInit, hErr := e.InitPublicAPIForAccount(ctx, hostAcc.ID, ""); hErr == nil && hostInit != nil {
							sharedFallbackProject = strings.TrimSpace(hostInit.QuotaProject)
							out.QuotaProject = sharedFallbackProject
						}
					}
					if sharedFallbackProject != "" {
						plan.projectID = sharedFallbackProject
						plan.resultMode = "host_shared"
						plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Dedicated project creation hit host limit (%v); falling back to shared project %q", cErr, sharedFallbackProject))
					} else {
						plan.prepErr = fmt.Errorf("failed to create dedicated project %q on host %s: %w", candidateID, hostAcc.Email, cErr)
						plans[i] = plan
						continue
					}
				}
			}

			// Ensure `colaboratory.googleapis.com` is enabled on plan.projectID using host credentials.
			if alreadyEn, enErr := e.ensureGCPServiceEnabled(ctx, hostHC, hostTok, plan.projectID, colabPublicAPIServiceName); enErr != nil {
				if isGCPUniversalTermsError(enErr) {
					out.NeedsTermsAcceptance = true
					out.TermsURL = gcpUniversalTermsURL
					plan.needsHostTS = true
					plan.prepErr = fmt.Errorf("host account %s must accept GCP Universal Terms of Service once (%s): %w", hostAcc.Email, gcpUniversalTermsURL, enErr)
					plans[i] = plan
					return out, plan.prepErr
				}
				plan.prepErr = fmt.Errorf("failed to enable %s on %q: %w", colabPublicAPIServiceName, plan.projectID, enErr)
				plans[i] = plan
				continue
			} else if alreadyEn {
				plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Confirmed %s enabled on %q", colabPublicAPIServiceName, plan.projectID))
			} else {
				plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Enabled %s on %q", colabPublicAPIServiceName, plan.projectID))
			}

			// Grant ONLY this target email `roles/serviceusage.serviceUsageConsumer` on this dedicated project.
			iamUpd, added, iamErr := e.grantServiceUsageConsumerIAM(ctx, hostHC, hostTok, plan.projectID, []string{ta.Email})
			if iamErr != nil {
				plan.prepErr = iamErr
				plans[i] = plan
				continue
			}
			if iamUpd {
				out.IAMUpdated = true
				out.AddedMembers = append(out.AddedMembers, added...)
			}
			plan.prepSteps = append(plan.prepSteps, fmt.Sprintf("Granted isolated serviceUsageConsumer to %s on %q", ta.Email, plan.projectID))
			plans[i] = plan
		}
	}

	// Phase 2: Verify all prepared targets in parallel so GCP IAM propagation (~30-60s)
	// runs concurrently across the whole batch instead of N × 60s serially!
	var wg sync.WaitGroup
	for i := range plans {
		plan := plans[i]
		if plan.prepErr != nil {
			out.Results[plan.idx] = &PublicAPIInitResult{
				AccountID:            plan.acc.ID,
				Email:                plan.acc.Email,
				Mode:                 plan.resultMode,
				HostAccountID:        hostAcc.ID,
				HostEmail:            hostAcc.Email,
				QuotaProject:         plan.projectID,
				ProjectCreated:       plan.created,
				NeedsTermsAcceptance: plan.needsHostTS,
				TermsURL:             gcpUniversalTermsURL,
				Detail:               plan.prepErr.Error(),
				Error:                plan.prepErr.Error(),
				Steps:                plan.prepSteps,
				Endpoint:             strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/") + "/v1beta/runtimes",
			}
			continue
		}
		wg.Add(1)
		go func(p targetPlan) {
			defer wg.Done()
			initRes, initErr := e.InitPublicAPIForAccount(ctx, p.acc.ID, p.projectID)
			if initRes == nil {
				initRes = &PublicAPIInitResult{
					AccountID:    p.acc.ID,
					Email:        p.acc.Email,
					QuotaProject: p.projectID,
					Endpoint:     strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/") + "/v1beta/runtimes",
				}
			}
			initRes.Mode = p.resultMode
			initRes.HostAccountID = hostAcc.ID
			initRes.HostEmail = hostAcc.Email
			initRes.ProjectCreated = initRes.ProjectCreated || p.created
			initRes.Steps = append(p.prepSteps, initRes.Steps...)
			if initErr != nil {
				initRes.Error = initErr.Error()
				if initRes.Detail == "" {
					initRes.Detail = initErr.Error()
				}
			}
			out.Results[p.idx] = initRes
		}(plan)
	}
	wg.Wait()
	return out, nil
}

// BatchInitPublicAPI runs smart pool-wide v2 Public API onboarding across Colab accounts:
//   - "self_then_dedicated" (default): first tries each account's own independent free project;
//     accounts hitting GCP Universal ToS (`UREQ_TOS_NOT_ACCEPTED`) automatically get a 1-to-1
//     dedicated free project hosted by `host_account_id` (or an auto-detected ToS-accepted host,
//     including a paused FREE Gmail account dedicated solely to quota hosting).
//   - "self_only": only tries per-account self-owned projects and lists accounts needing ToS clicks.
//   - "dedicated" / "shared": directly uses the host account in 1-to-1 dedicated or shared mode.
func (e *Engine) BatchInitPublicAPI(ctx context.Context, req PublicAPIBatchInitRequest) (*PublicAPIBatchInitResult, error) {
	if e == nil || e.st == nil {
		return nil, errors.New("runtime store unavailable")
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "self_then_dedicated"
	}
	switch mode {
	case "self_then_dedicated", "self_only", "dedicated", "shared":
	default:
		return nil, fmt.Errorf("invalid batch mode %q", mode)
	}
	customProject := strings.ToLower(strings.TrimSpace(req.CustomProjectID))
	if customProject != "" && !gcpProjectIDRegexp.MatchString(customProject) {
		return nil, fmt.Errorf("invalid custom_project_id %q", customProject)
	}

	var allAccounts []*models.Account
	var err error
	if e.pool != nil {
		allAccounts, err = e.pool.ListAccounts(ctx)
	} else {
		allAccounts, err = e.st.ListAccounts(ctx)
	}
	if err != nil {
		return nil, err
	}

	byID := make(map[string]*models.Account, len(allAccounts))
	for _, a := range allAccounts {
		if a != nil {
			byID[a.ID] = a
		}
	}

	var targets []*models.Account
	if len(req.AccountIDs) > 0 {
		seen := make(map[string]bool)
		for _, id := range req.AccountIDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if a := byID[id]; a != nil && a.EffectiveProvider() == models.ProviderColab {
				targets = append(targets, a)
			}
		}
	} else {
		for _, a := range allAccounts {
			if a == nil || a.EffectiveProvider() != models.ProviderColab {
				continue
			}
			if !a.Enabled || a.Health == models.HealthRevokedByUser || a.Health == models.HealthAuthExpired || a.Health == models.HealthQuarantinedDenylist {
				continue
			}
			targets = append(targets, a)
		}
	}

	out := &PublicAPIBatchInitResult{
		Mode:     mode,
		Total:    len(targets),
		TermsURL: gcpUniversalTermsURL,
		Results:  make([]*PublicAPIInitResult, 0, len(targets)),
	}
	if len(targets) == 0 {
		return out, nil
	}

	// Custom manual project ID override: bind all targets in parallel.
	if customProject != "" {
		resSlice := make([]*PublicAPIInitResult, len(targets))
		var wg sync.WaitGroup
		for i, ta := range targets {
			wg.Add(1)
			go func(idx int, acc *models.Account) {
				defer wg.Done()
				r, iErr := e.InitPublicAPIForAccount(ctx, acc.ID, customProject)
				if r == nil {
					r = &PublicAPIInitResult{AccountID: acc.ID, Email: acc.Email, QuotaProject: customProject}
				}
				r.Mode = "manual"
				if iErr != nil {
					r.Error = iErr.Error()
				}
				resSlice[idx] = r
			}(i, ta)
		}
		wg.Wait()
		for _, r := range resSlice {
			out.Results = append(out.Results, r)
			if r.PublicAPISupported {
				out.NewlyActivated++
			} else {
				out.FailedCount++
			}
		}
		return out, nil
	}

	// Helper to locate the best ready host account (preferring a paused/FREE account already initialized,
	// else any already-initialized Colab account).
	pickAutoHost := func() *models.Account {
		if hid := strings.TrimSpace(req.HostAccountID); hid != "" {
			return byID[hid]
		}
		var paidHost *models.Account
		for _, a := range allAccounts {
			if a == nil || a.EffectiveProvider() != models.ProviderColab {
				continue
			}
			if a.Health == models.HealthRevokedByUser || a.Health == models.HealthAuthExpired {
				continue
			}
			if a.PublicAPISupported && strings.TrimSpace(a.QuotaProject) != "" {
				if a.SubscriptionTier == models.TierFree || !a.Enabled {
					return a
				}
				if paidHost == nil {
					paidHost = a
				}
			}
		}
		return paidHost
	}

	pending := make([]*models.Account, 0, len(targets))
	for _, ta := range targets {
		if !req.ForceReinit && ta.PublicAPISupported && strings.TrimSpace(ta.QuotaProject) != "" {
			out.AlreadyReady++
			out.Results = append(out.Results, &PublicAPIInitResult{
				AccountID:          ta.ID,
				Email:              ta.Email,
				Mode:               "already_ready",
				QuotaProject:       ta.QuotaProject,
				APIEnabled:         true,
				PublicAPISupported: true,
				HTTPStatus:         http.StatusOK,
				Detail:             "v1beta/runtimes ready",
				Steps:              []string{fmt.Sprintf("Already initialized with quota_project=%s", ta.QuotaProject)},
				Endpoint:           strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/") + "/v1beta/runtimes",
			})
			continue
		}
		pending = append(pending, ta)
	}
	if len(pending) == 0 {
		return out, nil
	}

	var delegateTargets []*models.Account
	delegateTargetIdx := make(map[string]int)

	if mode == "self_then_dedicated" || mode == "self_only" {
		// Step 1: Try each pending account's OWN isolated GCP project first.
		for _, ta := range pending {
			r, iErr := e.InitPublicAPIForAccount(ctx, ta.ID, "")
			if r == nil {
				r = &PublicAPIInitResult{
					AccountID: ta.ID,
					Email:     ta.Email,
					Endpoint:  strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/") + "/v1beta/runtimes",
				}
			}
			if iErr != nil {
				r.Error = iErr.Error()
				if r.Detail == "" {
					r.Detail = iErr.Error()
				}
				if isGCPUniversalTermsError(iErr) {
					r.NeedsTermsAcceptance = true
					r.TermsURL = gcpUniversalTermsURL
				}
			}
			if r.PublicAPISupported {
				r.Mode = "self"
				out.NewlyActivated++
				out.Results = append(out.Results, r)
				// Refresh cached snapshot so this newly activated account can also act as a host if needed!
				if reloaded := e.lookupAccountBestEffort(ctx, ta.ID); reloaded != nil {
					byID[ta.ID] = reloaded
					for idx, a := range allAccounts {
						if a != nil && a.ID == ta.ID {
							allAccounts[idx] = reloaded
						}
					}
				}
				continue
			}
			if mode == "self_then_dedicated" {
				delegateTargetIdx[ta.ID] = len(out.Results)
				delegateTargets = append(delegateTargets, ta)
			} else {
				if r.NeedsTermsAcceptance {
					out.NeedsTermsCount++
				} else {
					out.FailedCount++
				}
			}
			out.Results = append(out.Results, r)
		}
	} else {
		for _, ta := range pending {
			delegateTargetIdx[ta.ID] = len(out.Results)
			delegateTargets = append(delegateTargets, ta)
			out.Results = append(out.Results, nil)
		}
	}

	if len(delegateTargets) > 0 {
		hostAcc := pickAutoHost()
		// If user explicitly chose a host (e.g. a free Gmail account) that hasn't been initialized yet,
		// try auto-initializing the host once before delegating.
		if hostAcc != nil && (!hostAcc.PublicAPISupported || strings.TrimSpace(hostAcc.QuotaProject) == "") {
			hRes, hErr := e.InitPublicAPIForAccount(ctx, hostAcc.ID, "")
			if hErr != nil || hRes == nil || !hRes.PublicAPISupported {
				out.HostAccountID = hostAcc.ID
				out.HostEmail = hostAcc.Email
				out.NeedsHostGuidance = true
				for _, ta := range delegateTargets {
					idx := delegateTargetIdx[ta.ID]
					if out.Results[idx] == nil {
						errMsg := fmt.Sprintf("host account %s must accept GCP Universal Terms of Service first (%s)", hostAcc.Email, gcpUniversalTermsURL)
						if hErr != nil {
							errMsg = hErr.Error()
						}
						out.Results[idx] = &PublicAPIInitResult{
							AccountID:            ta.ID,
							Email:                ta.Email,
							HostAccountID:        hostAcc.ID,
							HostEmail:            hostAcc.Email,
							NeedsTermsAcceptance: true,
							TermsURL:             gcpUniversalTermsURL,
							Detail:               errMsg,
							Error:                errMsg,
						}
					}
					out.NeedsTermsCount++
				}
				return out, nil
			}
			if reloaded := e.lookupAccountBestEffort(ctx, hostAcc.ID); reloaded != nil {
				hostAcc = reloaded
			}
		}

		if hostAcc == nil {
			// ZERO accounts in the pool have accepted GCP Universal ToS yet!
			out.NeedsHostGuidance = true
			for _, ta := range delegateTargets {
				idx := delegateTargetIdx[ta.ID]
				if out.Results[idx] != nil && out.Results[idx].NeedsTermsAcceptance {
					out.NeedsTermsCount++
				} else {
					if out.Results[idx] == nil {
						out.Results[idx] = &PublicAPIInitResult{
							AccountID:            ta.ID,
							Email:                ta.Email,
							NeedsTermsAcceptance: true,
							TermsURL:             gcpUniversalTermsURL,
							Detail:               "No ToS-accepted GCP host account found in pool",
							Error:                "No ToS-accepted GCP host account found in pool",
						}
						out.NeedsTermsCount++
					} else {
						out.FailedCount++
					}
				}
			}
			return out, nil
		}

		out.HostAccountID = hostAcc.ID
		out.HostEmail = hostAcc.Email
		shareMode := "dedicated"
		if mode == "shared" {
			shareMode = "shared"
		}
		targetIDs := make([]string, 0, len(delegateTargets))
		for _, ta := range delegateTargets {
			if ta.ID == hostAcc.ID {
				// Host itself is already ready!
				idx := delegateTargetIdx[ta.ID]
				out.Results[idx] = &PublicAPIInitResult{
					AccountID:          hostAcc.ID,
					Email:              hostAcc.Email,
					Mode:               "self",
					QuotaProject:       hostAcc.QuotaProject,
					APIEnabled:         true,
					PublicAPISupported: true,
					HTTPStatus:         http.StatusOK,
					Detail:             "v1beta/runtimes ready",
					Steps:              []string{fmt.Sprintf("Host account initialized with quota_project=%s", hostAcc.QuotaProject)},
				}
				out.NewlyActivated++
				continue
			}
			targetIDs = append(targetIDs, ta.ID)
		}
		if len(targetIDs) > 0 {
			shareRes, shareErr := e.SharePublicAPIQuotaProjectWithMode(ctx, hostAcc.ID, targetIDs, shareMode)
			handled := make(map[string]bool, len(targetIDs))
			if shareRes != nil {
				for _, sr := range shareRes.Results {
					if sr == nil {
						continue
					}
					handled[sr.AccountID] = true
					if idx, ok := delegateTargetIdx[sr.AccountID]; ok {
						out.Results[idx] = sr
					} else {
						out.Results = append(out.Results, sr)
					}
					if sr.PublicAPISupported {
						out.NewlyActivated++
					} else if sr.NeedsTermsAcceptance {
						out.NeedsTermsCount++
					} else {
						out.FailedCount++
					}
				}
			}
			// SharePublicAPIQuotaProjectWithMode pre-allocates `Results` with nil slots before
			// returning early on host-level IAM/init errors, so always inspect every unhandled
			// target rather than checking `len(shareRes.Results) == 0`.
			if shareErr != nil || len(handled) < len(targetIDs) {
				needsTerms := (shareRes != nil && shareRes.NeedsTermsAcceptance) || (shareErr != nil && isGCPUniversalTermsError(shareErr))
				if needsTerms {
					out.NeedsHostGuidance = true
				}
				errText := "host delegation failed"
				if shareErr != nil {
					errText = shareErr.Error()
				}
				for _, tid := range targetIDs {
					if handled[tid] {
						continue
					}
					idx := delegateTargetIdx[tid]
					ta := byID[tid]
					email := ""
					if ta != nil {
						email = ta.Email
					}
					if out.Results[idx] == nil {
						out.Results[idx] = &PublicAPIInitResult{
							AccountID:            tid,
							Email:                email,
							HostAccountID:        hostAcc.ID,
							HostEmail:            hostAcc.Email,
							NeedsTermsAcceptance: needsTerms,
							TermsURL:             gcpUniversalTermsURL,
							Detail:               errText,
							Error:                errText,
						}
					} else if shareErr != nil && out.Results[idx].Error == "" {
						out.Results[idx].Error = errText
						out.Results[idx].Detail = firstNonEmpty(out.Results[idx].Detail, errText)
					}
					if out.Results[idx].NeedsTermsAcceptance {
						out.NeedsTermsCount++
					} else {
						out.FailedCount++
					}
				}
			}
		}
	}

	if mode == "self_only" && out.NeedsTermsCount > 0 && pickAutoHost() == nil {
		out.NeedsHostGuidance = true
	}
	return out, nil
}

// GetPublicAPIAutoInitStatus returns a snapshot of the background v2 auto-init runner.
func (e *Engine) GetPublicAPIAutoInitStatus() PublicAPIAutoInitStatus {
	if e == nil {
		return PublicAPIAutoInitStatus{TermsURL: gcpUniversalTermsURL}
	}
	e.publicAPIAutoStateMu.Lock()
	st := e.publicAPIAutoStatus
	e.publicAPIAutoStateMu.Unlock()
	if st.TermsURL == "" {
		st.TermsURL = gcpUniversalTermsURL
	}
	return st
}

// TriggerPublicAPIAutoInitAsync launches a non-blocking background auto-init run (used when a
// new Google account is added via OAuth or credential import).
func (e *Engine) TriggerPublicAPIAutoInitAsync(trigger string, triggerAccountID string) {
	if e == nil || e.opts.DemoMode || e.isShuttingDown() {
		return
	}
	go func() {
		parent := e.bgCtx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		defer cancel()
		_ = e.RunPublicAPIAutoInit(ctx, trigger, triggerAccountID)
	}()
}

// RunPublicAPIAutoInit automatically detects uninitialized Google Colab accounts and activates
// Google's official VS Code v2 Public API with ZERO manual clicks:
//   - On OAuth onboarding (`triggerAccountID != ""`): tries the newly added account's own free
//     GCP project first; if it succeeds (e.g., user just added a free Gmail host that accepted
//     GCP Universal ToS), automatically unlocks ALL waiting OAuth-only accounts in the pool with
//     1-to-1 isolated projects! If the new account itself lacks ToS acceptance and a ready host
//     already exists, automatically creates a 1-to-1 dedicated project for it via that host.
//   - On startup (`triggerAccountID == ""`): silently activates any unready enabled Colab
//     accounts via `self_then_dedicated`; if zero accounts have accepted ToS, records
//     `NeedsHostGuidance = true` once without spamming Google.
func (e *Engine) RunPublicAPIAutoInit(ctx context.Context, trigger string, triggerAccountID string) *PublicAPIBatchInitResult {
	if e == nil || e.st == nil || e.opts.DemoMode {
		return nil
	}
	e.publicAPIAutoMu.Lock()
	defer e.publicAPIAutoMu.Unlock()

	if ctx.Err() != nil {
		return nil
	}
	trigger = firstNonEmpty(strings.TrimSpace(trigger), "auto")
	triggerAccountID = strings.TrimSpace(triggerAccountID)

	var allAccounts []*models.Account
	var err error
	if e.pool != nil {
		allAccounts, err = e.pool.ListAccounts(ctx)
	} else {
		allAccounts, err = e.st.ListAccounts(ctx)
	}
	if err != nil {
		return nil
	}

	// Quick zero-network exit on startup if every enabled Colab account is already v2-ready!
	if triggerAccountID == "" {
		hasPending := false
		for _, a := range allAccounts {
			if a == nil || a.EffectiveProvider() != models.ProviderColab || !a.Enabled {
				continue
			}
			if a.Health == models.HealthRevokedByUser || a.Health == models.HealthAuthExpired || a.Health == models.HealthQuarantinedDenylist {
				continue
			}
			if !a.PublicAPISupported || strings.TrimSpace(a.QuotaProject) == "" {
				hasPending = true
				break
			}
		}
		if !hasPending {
			now := time.Now().UTC()
			e.publicAPIAutoStateMu.Lock()
			e.publicAPIAutoStatus = PublicAPIAutoInitStatus{
				Running:           false,
				Trigger:           trigger,
				CompletedAt:       &now,
				NeedsHostGuidance: false,
				TermsURL:          gcpUniversalTermsURL,
			}
			e.publicAPIAutoStateMu.Unlock()
			return nil
		}
	}

	startedAt := time.Now().UTC()
	e.publicAPIAutoStateMu.Lock()
	e.publicAPIAutoStatus = PublicAPIAutoInitStatus{
		Running:   true,
		Trigger:   trigger,
		StartedAt: &startedAt,
		TermsURL:  gcpUniversalTermsURL,
	}
	e.publicAPIAutoStateMu.Unlock()

	var batchRes *PublicAPIBatchInitResult
	var runErr error

	if triggerAccountID != "" {
		acc := e.lookupAccountBestEffort(ctx, triggerAccountID)
		if acc != nil && acc.EffectiveProvider() == models.ProviderColab &&
			acc.Health != models.HealthRevokedByUser && acc.Health != models.HealthAuthExpired {
			// 1. Try initializing the newly added account itself (works even for FREE / PAUSED hosts!).
			var selfRes *PublicAPIInitResult
			if acc.PublicAPISupported && strings.TrimSpace(acc.QuotaProject) != "" {
				selfRes = &PublicAPIInitResult{
					AccountID:          acc.ID,
					Email:              acc.Email,
					Mode:               "already_ready",
					QuotaProject:       acc.QuotaProject,
					PublicAPISupported: true,
					HTTPStatus:         http.StatusOK,
				}
			} else {
				var selfErr error
				selfRes, selfErr = e.InitPublicAPIForAccount(ctx, acc.ID, "")
				if selfErr != nil && selfRes == nil {
					selfRes = &PublicAPIInitResult{
						AccountID:            acc.ID,
						Email:                acc.Email,
						NeedsTermsAcceptance: isGCPUniversalTermsError(selfErr),
						TermsURL:             gcpUniversalTermsURL,
						Error:                selfErr.Error(),
						Detail:               selfErr.Error(),
					}
				}
			}

			if selfRes != nil && selfRes.PublicAPISupported {
				// The newly added account succeeded! Immediately sweep any waiting enabled accounts
				// using this account as a ready host if needed (unlocks entire pool when user adds 1 free Gmail!).
				batchRes, runErr = e.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{
					Mode:          "self_then_dedicated",
					HostAccountID: acc.ID,
				})
			} else {
				// The newly added account itself needs ToS acceptance (or lacks cloud-platform scope):
				// immediately try 1-to-1 dedicated provisioning via any already-ready host in the pool!
				batchRes, runErr = e.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{
					AccountIDs: []string{acc.ID},
					Mode:       "dedicated",
				})
			}
		}
	} else {
		batchRes, runErr = e.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{
			Mode: "self_then_dedicated",
		})
	}

	doneAt := time.Now().UTC()
	e.publicAPIAutoStateMu.Lock()
	st := PublicAPIAutoInitStatus{
		Running:     false,
		Trigger:     trigger,
		StartedAt:   &startedAt,
		CompletedAt: &doneAt,
		TermsURL:    gcpUniversalTermsURL,
		LastResult:  batchRes,
	}
	if batchRes != nil {
		st.NeedsHostGuidance = batchRes.NeedsHostGuidance
	}
	if runErr != nil {
		st.LastError = runErr.Error()
	}
	e.publicAPIAutoStatus = st
	e.publicAPIAutoStateMu.Unlock()

	if e.hub != nil && e.pool != nil {
		if summary, sErr := e.pool.GetQuotaSummary(ctx); sErr == nil && summary != nil {
			e.publishEvent(models.WSEventQuotaUpdated, summary)
		}
	}
	return batchRes
}

// createRuntimeViaPublicAPI executes the exact Google Colab v2 Public API allocation sequence
// used by `googlecolab/colab-vscode` (`src/jupyter/assignments.ts` + `src/colab/client/v2`):
//
//  1. `POST {PublicAPIBaseURL}/v1beta/runtimes?requestId=<uuid>` with `{runtimeSpec: {variant, accelerator, shape}}`
//  2. If `operation.done == false`, calls `GET {PublicAPIBaseURL}/v1/operations/{id}:wait?timeout=<secs>s`
//     (up to 200s server-side wait, completely avoiding `/tun/m/assign`'s ~30s GFE synchronous cutoff!)
//  3. Parses structured Google RPC errors (`DENYLISTED`, `TOO_MANY_ACTIVE_RUNTIMES`, `QUOTA_EXCEEDED_USAGE_TIME`,
//     `FAILED_PRECONDITION`) into ColabHive's circuit-breaker error types.
func (e *Engine) createRuntimeViaPublicAPI(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	spec models.HardwareSpec,
	highMem bool,
	client *http.Client,
	accessToken string,
	waitTimeout time.Duration,
) (*assignResponseWire, error) {
	base := strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/")
	if base == "" {
		return nil, errPublicAPIUnsupported
	}
	quotaProject := effectiveQuotaProject(acc)
	if waitTimeout <= 0 {
		waitTimeout = time.Duration(publicAPIMaxWaitSec) * time.Second
	}
	if waitTimeout > time.Duration(publicAPIMaxWaitSec)*time.Second {
		waitTimeout = time.Duration(publicAPIMaxWaitSec) * time.Second
	}

	reqAcc := spec.WireAccelerator
	if tier == models.AcceleratorCPU || reqAcc == "" {
		reqAcc = "NONE"
	}
	payload := publicAPIRuntime{
		RuntimeSpec: &publicAPIRuntimeSpec{
			Variant:     denormalizePublicAPIVariant(tier, spec),
			Accelerator: reqAcc,
			Shape:       denormalizePublicAPIShape(tier, highMem),
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	requestID := uuid.NewString()
	createURL := fmt.Sprintf("%s/v1beta/runtimes?requestId=%s", base, url.QueryEscape(requestID))
	start := time.Now()

	createCtx, cancelCreate := context.WithTimeout(ctx, 30*time.Second)
	req, err := http.NewRequestWithContext(createCtx, http.MethodPost, createURL, bytes.NewReader(bodyBytes))
	if err != nil {
		cancelCreate()
		return nil, err
	}
	setPublicAPIHeaders(req, accessToken, quotaProject)
	req.Header.Set("Content-Type", "application/json")

	resp, doErr := client.Do(req)
	if doErr != nil {
		cancelCreate()
		return nil, doErr
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	cancelCreate()
	if readErr != nil {
		return nil, fmt.Errorf("read v2 createRuntime response: %w", readErr)
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		parsedErr := parsePublicAPIErrorStatus(resp.StatusCode, raw, time.Since(start))
		// Preserve genuine DENYLISTED / PERMISSION_DENIED account bans instead of silently ignoring!
		var denyErr *assignOutcomeDenylistedError
		if errors.As(parsedErr, &denyErr) {
			return nil, denyErr
		}
		e.setCachedPublicAPICap(acc.ID, quotaProject, false, resp.StatusCode, sanitizeHTTPStatusBody(resp.StatusCode, string(raw)), time.Now().UTC())
		return nil, errPublicAPIUnsupported
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parsePublicAPIErrorStatus(resp.StatusCode, raw, time.Since(start))
	}

	var op publicAPIOperation
	cleanCreate := bytes.TrimSpace(stripXSSIPrefix(raw))
	if len(cleanCreate) == 0 || json.Unmarshal(cleanCreate, &op) != nil ||
		(!op.Done && strings.TrimSpace(op.Name) == "" && op.Error == nil && op.Response == nil) {
		e.setCachedPublicAPICap(acc.ID, quotaProject, false, resp.StatusCode, "unexpected non-operation createRuntime response", time.Now().UTC())
		return nil, errPublicAPIUnsupported
	}

	if !op.Done {
		opID := strings.TrimPrefix(strings.TrimSpace(op.Name), "operations/")
		if opID == "" {
			return nil, errors.New("colab public API v2 createRuntime returned incomplete operation without name")
		}
		if ctx.Err() != nil {
			e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
			return nil, ctx.Err()
		}
		waitSecs := int(waitTimeout / time.Second)
		if waitSecs < 10 {
			waitSecs = 10
		}
		if waitSecs > publicAPIMaxWaitSec {
			waitSecs = publicAPIMaxWaitSec
		}
		if dl, ok := ctx.Deadline(); ok {
			rem := int(time.Until(dl).Seconds()) - 2
			if rem >= 5 && rem < waitSecs {
				waitSecs = rem
			}
		}

		// Use a cloned http.Client with Timeout=0 so engine.go's default 60s client timeout
		// never truncates a 200s waitOperation; waitCtx enforces the exact deadline cleanly.
		waitClient := cloneHTTPClientWithNoTimeout(client)
		waitURL := fmt.Sprintf("%s/v1/operations/%s:wait?timeout=%ds", base, url.PathEscape(opID), waitSecs)
		waitCtx, cancelWait := context.WithTimeout(ctx, time.Duration(waitSecs+15)*time.Second)
		wReq, wErr := http.NewRequestWithContext(waitCtx, http.MethodGet, waitURL, nil)
		if wErr != nil {
			cancelWait()
			e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
			return nil, wErr
		}
		setPublicAPIHeaders(wReq, accessToken, quotaProject)

		wResp, wDoErr := waitClient.Do(wReq)
		if wDoErr != nil {
			waitTimedOut := errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
			cancelWait()
			if ctx.Err() != nil {
				e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
				return nil, ctx.Err()
			}
			if waitTimedOut {
				e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
				return nil, &assignCapacityTimeoutError{
					Tier:    tier,
					Timeout: time.Duration(waitSecs) * time.Second,
					Err:     wDoErr,
				}
			}
			return nil, wDoErr
		}
		wRaw, wReadErr := io.ReadAll(io.LimitReader(wResp.Body, 2<<20))
		_ = wResp.Body.Close()
		waitTimedOut := errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancelWait()
		if wReadErr != nil {
			if ctx.Err() != nil {
				e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
				return nil, ctx.Err()
			}
			if waitTimedOut {
				e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
				return nil, &assignCapacityTimeoutError{
					Tier:    tier,
					Timeout: time.Duration(waitSecs) * time.Second,
					Err:     wReadErr,
				}
			}
			return nil, fmt.Errorf("read v2 waitOperation response: %w", wReadErr)
		}

		if wResp.StatusCode < 200 || wResp.StatusCode >= 300 {
			return nil, parsePublicAPIErrorStatus(wResp.StatusCode, wRaw, time.Since(start))
		}
		op = publicAPIOperation{}
		if err := json.Unmarshal(bytes.TrimSpace(stripXSSIPrefix(wRaw)), &op); err != nil {
			return nil, fmt.Errorf("decode v2 waitOperation response: %w", err)
		}
		if !op.Done {
			e.reconcileCanceledV2OperationAsync(acc, opID, tier, client, accessToken)
		}
	}

	if op.Error != nil {
		return nil, mapPublicAPIOperationStatus(op.Error, http.StatusOK, time.Since(start))
	}
	if !op.Done {
		return nil, &assignCapacityTimeoutError{
			Tier:    tier,
			Timeout: time.Since(start),
			Err:     errors.New("colab public API v2 waitOperation timed out before runtime ready"),
		}
	}
	if op.Response == nil || op.Response.ConnectionInfo == nil {
		return nil, errors.New("colab public API v2 operation completed without runtime connectionInfo")
	}

	rt := op.Response
	ci := rt.ConnectionInfo
	ep := strings.TrimSpace(ci.Endpoint)
	if ep == "" {
		ep = strings.TrimPrefix(strings.TrimSpace(rt.Name), "runtimes/")
	}
	if ep == "" || strings.TrimSpace(ci.URL) == "" || strings.TrimSpace(ci.Token) == "" {
		return nil, errors.New("colab public API v2 returned incomplete connectionInfo")
	}

	expSec := 3600
	if expStr := strings.TrimSpace(ci.ExpireTime); expStr != "" {
		if tExp, pErr := time.Parse(time.RFC3339, expStr); pErr == nil {
			if rem := int(time.Until(tExp).Seconds()); rem > 0 {
				expSec = rem
			}
		}
	}
	actualAcc := reqAcc
	wireShape := 0
	if rt.RuntimeSpec != nil {
		if a := strings.TrimSpace(rt.RuntimeSpec.Accelerator); a != "" {
			actualAcc = a
		}
		wireShape = normalizePublicAPIWireShape(rt.RuntimeSpec.Shape)
	}

	rtName := strings.TrimSpace(rt.Name)
	if rtName == "" && ep != "" {
		rtName = "runtimes/" + ep
	}
	return &assignResponseWire{
		Accelerator:  actualAcc,
		Endpoint:     ep,
		RuntimeName:  rtName,
		MachineShape: wireShape,
		RuntimeProxyInfo: &runtimeProxyInfoWire{
			Token:                 strings.TrimSpace(ci.Token),
			TokenExpiresInSeconds: expSec,
			URL:                   strings.TrimSpace(ci.URL),
		},
	}, nil
}

// listRuntimesViaPublicAPI queries `GET /v1beta/runtimes` and converts active runtimes into
// ColabHive's normalized `parsedRemoteAssignment` representation.
func (e *Engine) listRuntimesViaPublicAPI(
	ctx context.Context,
	acc *models.Account,
	client *http.Client,
	accessToken string,
) ([]parsedRemoteAssignment, error) {
	base := strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/")
	if base == "" {
		return nil, errPublicAPIUnsupported
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/v1beta/runtimes", nil)
	if err != nil {
		return nil, err
	}
	setPublicAPIHeaders(req, accessToken, effectiveQuotaProject(acc))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return nil, errPublicAPIUnsupported
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET /v1beta/runtimes HTTP %d", resp.StatusCode)
	}

	var env publicAPIListRuntimesResp
	clean := bytes.TrimSpace(stripXSSIPrefix(raw))
	if len(clean) > 0 {
		if err := json.Unmarshal(clean, &env); err != nil {
			return nil, fmt.Errorf("decode /v1beta/runtimes JSON: %w", err)
		}
	}

	out := make([]parsedRemoteAssignment, 0, len(env.Runtimes))
	for _, r := range env.Runtimes {
		ep := ""
		var proxyURL, proxyTok string
		tokenTTL := 3600
		if r.ConnectionInfo != nil {
			ep = strings.TrimSpace(r.ConnectionInfo.Endpoint)
			proxyURL = strings.TrimSpace(r.ConnectionInfo.URL)
			proxyTok = strings.TrimSpace(r.ConnectionInfo.Token)
			if expStr := strings.TrimSpace(r.ConnectionInfo.ExpireTime); expStr != "" {
				if tExp, pErr := time.Parse(time.RFC3339, expStr); pErr == nil {
					if rem := int(time.Until(tExp).Seconds()); rem > 0 {
						tokenTTL = rem
					}
				}
			}
		}
		if ep == "" {
			ep = strings.TrimPrefix(strings.TrimSpace(r.Name), "runtimes/")
		}
		if ep == "" {
			continue
		}
		rawAcc := ""
		rawVar := ""
		rawShape := ""
		if r.RuntimeSpec != nil {
			rawAcc = r.RuntimeSpec.Accelerator
			rawVar = r.RuntimeSpec.Variant
			rawShape = r.RuntimeSpec.Shape
		}
		accel, variant := parseAssignmentAcceleratorAndVariant(rawAcc, rawVar, ep)
		shape := parseAssignmentMachineShape(normalizePublicAPIWireShape(rawShape), accel)
		rtName := strings.TrimSpace(r.Name)
		if rtName == "" {
			rtName = "runtimes/" + ep
		}
		out = append(out, parsedRemoteAssignment{
			Endpoint:     ep,
			RuntimeName:  rtName,
			Backend:      models.BackendPublicAPI,
			Accelerator:  accel,
			Variant:      variant,
			Shape:        shape,
			ProxyURL:     strings.TrimRight(proxyURL, "/"),
			ProxyToken:   proxyTok,
			TokenTTLSecs: tokenTTL,
		})
	}
	return out, nil
}

// deleteRuntimeViaPublicAPI calls `DELETE /v1beta/runtimes/{id}?allowMissing=true`.
func (e *Engine) deleteRuntimeViaPublicAPI(
	ctx context.Context,
	acc *models.Account,
	client *http.Client,
	accessToken string,
	endpoint string,
) error {
	base := strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/")
	if base == "" {
		return errPublicAPIUnsupported
	}
	ep := strings.TrimPrefix(strings.TrimSpace(endpoint), "runtimes/")
	if ep == "" {
		return errors.New("empty runtime endpoint")
	}
	delURL := fmt.Sprintf("%s/v1beta/runtimes/%s?allowMissing=true", base, url.PathEscape(ep))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, delURL, nil)
	if err != nil {
		return err
	}
	setPublicAPIHeaders(req, accessToken, effectiveQuotaProject(acc))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	if resp.StatusCode == http.StatusForbidden {
		return errPublicAPIUnsupported
	}
	return parsePublicAPIErrorStatus(resp.StatusCode, raw, 0)
}

func cloneHTTPClientWithNoTimeout(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{}
	}
	cp := *client
	cp.Timeout = 0
	return &cp
}

// reconcileCanceledV2OperationAsync watches an abandoned or timed-out v2 `createRuntime` LRO
// in the background so if Google still commits a GPU VM after caller cancellation (e.g., hedged
// grab winner canceled losing legs, or ticket canceled mid-wait), it is either adopted for a
// still-waiting scarce-GPU ticket or cleanly deleted via `DELETE /v1beta/runtimes/{id}` instead
// of burning Compute Units forever as an orphan AdoptedExternal session.
func (e *Engine) reconcileCanceledV2OperationAsync(
	acc *models.Account,
	opID string,
	tier models.AcceleratorType,
	client *http.Client,
	accessToken string,
) {
	if e == nil || acc == nil || strings.TrimSpace(opID) == "" || client == nil || strings.TrimSpace(accessToken) == "" {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(e.opts.PublicAPIBaseURL), "/")
	if base == "" {
		return
	}
	e.bgMu.Lock()
	if e.bgClosed || e.bgCtx == nil || e.bgCtx.Err() != nil {
		e.bgMu.Unlock()
		return
	}
	baseCtx := e.bgCtx
	e.bgWg.Add(1)
	e.bgMu.Unlock()

	accCopy := *acc
	quotaProject := effectiveQuotaProject(&accCopy)
	waitClient := cloneHTTPClientWithNoTimeout(client)

	go func() {
		defer e.bgWg.Done()
		deadline := time.Now().Add(90 * time.Second)
		var op publicAPIOperation
		for time.Now().Before(deadline) {
			if baseCtx.Err() != nil {
				return
			}
			remSec := int(time.Until(deadline).Seconds())
			if remSec < 5 {
				remSec = 5
			}
			if remSec > 45 {
				remSec = 45
			}
			waitURL := fmt.Sprintf("%s/v1/operations/%s:wait?timeout=%ds", base, url.PathEscape(opID), remSec)
			reqCtx, cancel := context.WithTimeout(baseCtx, time.Duration(remSec+10)*time.Second)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, waitURL, nil)
			if err != nil {
				cancel()
				return
			}
			setPublicAPIHeaders(req, accessToken, quotaProject)
			resp, doErr := waitClient.Do(req)
			if doErr != nil {
				cancel()
				return
			}
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			_ = resp.Body.Close()
			cancel()
			if readErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return
			}
			op = publicAPIOperation{}
			if json.Unmarshal(bytes.TrimSpace(stripXSSIPrefix(raw)), &op) != nil {
				return
			}
			if op.Done {
				break
			}
		}
		if !op.Done || op.Error != nil || op.Response == nil {
			return
		}
		rt := op.Response
		ep := ""
		if rt.ConnectionInfo != nil {
			ep = strings.TrimSpace(rt.ConnectionInfo.Endpoint)
		}
		rtName := strings.TrimSpace(rt.Name)
		if ep == "" {
			ep = strings.TrimPrefix(rtName, "runtimes/")
		}
		if rtName == "" && ep != "" {
			rtName = "runtimes/" + ep
		}
		if ep == "" {
			return
		}
		// Never delete if a live managed session already owns this endpoint/runtime.
		if e.st != nil {
			if sessions, lErr := e.st.ListSessions(baseCtx); lErr == nil {
				for _, s := range sessions {
					if s == nil || s.AccountID != accCopy.ID || s.Status == models.SessionStopped || s.Status == models.SessionLost {
						continue
					}
					if s.Endpoint == ep || (rtName != "" && s.RuntimeName == rtName) {
						return
					}
				}
			}
		}
		if isScarceWarmPoolGPU(tier) && !e.opts.DisableBackgroundLoops {
			if e.hasCompatibleActiveGrabTicketForSessionWithOptions(&models.RuntimeSession{
				AccountID:   accCopy.ID,
				Accelerator: tier,
				Endpoint:    ep,
				RuntimeName: rtName,
				Backend:     models.BackendPublicAPI,
			}, &accCopy, true) {
				e.TriggerSyncAsync()
				return
			}
		}
		delCtx, delCancel := context.WithTimeout(baseCtx, 15*time.Second)
		delErr := e.deleteRuntimeViaPublicAPI(delCtx, &accCopy, client, accessToken, firstNonEmpty(rtName, ep))
		delCancel()
		if delErr != nil {
			e.recordPendingUnassignWithMeta(accCopy.ID, ep, rtName, models.BackendPublicAPI)
		}
	}()
}
