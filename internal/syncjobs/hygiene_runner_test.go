package syncjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type stubHygieneConnector struct {
	mu           sync.Mutex
	specs        []shared.HygieneCheckSpec
	detectFn     func(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error)
	applyFn      func(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error)
	dryRunFn     func(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error)
	detectCalls  int
	applyCalls   int
	dryRunCalls  int
	lastRules    map[string]any
	lastApplied  shared.CleanupOpportunity
	lastApplyCur string
}

func (c *stubHygieneConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (c *stubHygieneConnector) SystemInstructions(string) string               { return "" }
func (c *stubHygieneConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}
func (c *stubHygieneConnector) HygieneChecks() []shared.HygieneCheckSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]shared.HygieneCheckSpec(nil), c.specs...)
}

func (c *stubHygieneConnector) DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	c.mu.Lock()
	c.detectCalls++
	c.lastRules = shared.CloneHygieneMap(rules)
	fn := c.detectFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, checkID, rules)
	}
	return nil, nil
}

func (c *stubHygieneConnector) ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	c.mu.Lock()
	c.applyCalls++
	c.lastApplied = opp
	c.lastApplyCur = shared.HygieneApplyCursor(ctx)
	fn := c.applyFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, opp)
	}
	return shared.HygieneApplyResult{Applied: true, Message: "applied"}, nil
}

// stubHygieneDryConnector extends stubHygieneConnector with HygieneDryRunner.
type stubHygieneDryConnector struct {
	stubHygieneConnector
}

func (c *stubHygieneDryConnector) DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	c.mu.Lock()
	c.dryRunCalls++
	fn := c.dryRunFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, opp)
	}
	return shared.HygieneApplyResult{Applied: true, Message: "dry ok"}, nil
}

type plainBasicConnector struct{}

func (plainBasicConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (plainBasicConnector) SystemInstructions(string) string               { return "" }
func (plainBasicConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}

var (
	_ connectors.HygieneProvider = (*stubHygieneConnector)(nil)
	_ connectors.HygieneProvider = (*stubHygieneDryConnector)(nil)
	_ connectors.HygieneDryRunner = (*stubHygieneDryConnector)(nil)
	_ connectors.ServiceConnector = plainBasicConnector{}
)

type hygieneTestEnv struct {
	host   *fixtureHost
	store  *JobStore
	sched  *ScheduleStore
	hyg    *hygiene.Store
	run    *Runners
	reg    *RunnerRegistry
	worker *SyncWorker
	now    time.Time
}

func newHygieneTestEnv(t *testing.T, prom SyncMetrics) *hygieneTestEnv {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync_jobs.db")
	jobStore, err := OpenJobStore(nil, dbPath)
	if err != nil {
		t.Fatalf("OpenJobStore: %v", err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })
	schedStore, err := OpenScheduleStore(jobStore.DB(), dbPath)
	if err != nil {
		t.Fatalf("OpenScheduleStore: %v", err)
	}
	t.Cleanup(func() { _ = schedStore.Close() })
	hygStore, err := hygiene.OpenStore(jobStore.DB(), dbPath)
	if err != nil {
		t.Fatalf("hygiene.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = hygStore.Close() })

	h := newFixtureHost("https://aegis.example.com")
	h.services["svc-write"] = fixtureService{Name: "Svc Write", Action: "inject"}
	h.services["svc-other"] = fixtureService{Name: "Svc Other", Action: "inject"}
	h.services["svc-plain"] = fixtureService{Name: "Svc Plain", Action: "inject"}
	h.connectors["svc-plain"] = plainBasicConnector{}

	env := &hygieneTestEnv{
		host:  h,
		store: jobStore,
		sched: schedStore,
		hyg:   hygStore,
		now:   time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
	}
	clock := func() time.Time { return env.now }
	jobStore.now = clock
	schedStore.now = clock

	env.run = &Runners{
		Host:       h,
		Connectors: h.connectors,
		Jobs:       jobStore,
		Hygiene:    hygStore,
	}
	env.reg = NewRunnerRegistry()
	env.run.Register(env.reg)
	env.worker = NewSyncWorker(jobStore, env.reg, SyncWorkerOptions{
		Workers:   1,
		Prom:      prom,
		Schedules: schedStore,
		OnDone: func(job SyncJob, succeeded bool) {
			if succeeded && job.JobType != SyncJobTypeHygieneCheck && job.JobType != SyncJobTypeHygieneApply {
				h.InvalidateService(job.Service)
			}
		},
	})
	env.worker.now = clock
	return env
}

func (e *hygieneTestEnv) addConnector(id string, conn connectors.ServiceConnector) {
	e.host.services[id] = fixtureService{Name: id, Action: "inject"}
	e.host.connectors[id] = conn
}

func (e *hygieneTestEnv) addSimpleConnector(id string, spec shared.HygieneCheckSpec) *stubHygieneConnector {
	spec.Service = id
	c := &stubHygieneConnector{specs: []shared.HygieneCheckSpec{spec}}
	e.addConnector(id, c)
	return c
}

func TestRunnerRegistry_KindAgnosticHygieneRunners(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	for _, kind := range []string{"records", "contacts", "custom-udk", shared.HygieneKindScope} {
		if _, ok := env.reg.For(kind, SyncJobTypeHygieneCheck); !ok {
			t.Errorf("missing hygiene_check runner for kind %q", kind)
		}
		if _, ok := env.reg.For(kind, SyncJobTypeHygieneApply); !ok {
			t.Errorf("missing hygiene_apply runner for kind %q", kind)
		}
	}
	// Non-hygiene job types still enforce their registered kind.
	if _, ok := env.reg.For("records", SyncJobTypeFreshness); ok {
		t.Fatal("records must not resolve a freshness runner")
	}
	hasHygieneKind := false
	for _, k := range env.reg.Kinds() {
		if k == shared.HygieneKindScope {
			hasHygieneKind = true
		}
	}
	if !hasHygieneKind {
		t.Fatalf("Kinds = %v, want %q listed", env.reg.Kinds(), shared.HygieneKindScope)
	}

	// Exact (kind, job_type) registration still takes precedence over kind-agnostic fallback.
	custom := &stubRunner{kind: "records", jobTypes: []string{SyncJobTypeHygieneCheck}}
	env.reg.Register(custom)
	got, ok := env.reg.For("records", SyncJobTypeHygieneCheck)
	if !ok || got != custom {
		t.Fatalf("exact registration must take precedence: got=%v", got)
	}
	if got2, ok := env.reg.For("contacts", SyncJobTypeHygieneCheck); !ok || got2 == custom {
		t.Fatalf("other kinds must still hit kind-agnostic hygiene runner: got=%v ok=%v", got2, ok)
	}
}

func TestHygieneCheckRunner_DetectUpsertPreserveAndClear(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID:       "dup-items",
		Kind:     "records",
		Label:    "Duplicate items",
		CanApply: true,
		Rules: []shared.HygieneRuleField{
			{Key: "min_score", Label: "Min score", Type: shared.HygieneRuleTypeInt, Default: 80},
		},
	})

	var detected []shared.CleanupOpportunity
	conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
		return append([]shared.CleanupOpportunity(nil), detected...), nil
	}

	if _, err := env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc-write", CheckID: "dup-items", Enabled: true,
		Rules: map[string]any{"min_score": 92}, EverySeconds: 3600,
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1: detects fp1 and fp2 -> 2 found, 2 new, 0 cleared.
	detected = []shared.CleanupOpportunity{
		{Fingerprint: "fp1", Summary: "Dup 1", Items: []shared.HygieneItemRef{{ID: "a1", Label: "A"}, {ID: "a2", Label: "A2"}}},
		{Fingerprint: "fp2", Summary: "Dup 2", Items: []shared.HygieneItemRef{{ID: "b1", Label: "B"}, {ID: "b2", Label: "B2"}}},
	}
	j1, err := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	if err != nil {
		t.Fatal(err)
	}
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected job to run")
	}
	got1, _ := env.store.GetByID(j1.ID)
	if got1.State != SyncJobSucceeded {
		t.Fatalf("run 1 state = %s err=%s", got1.State, got1.LastError)
	}
	if conn.detectCalls != 1 || conn.lastRules["min_score"] != 92 {
		t.Fatalf("detectCalls=%d lastRules=%+v", conn.detectCalls, conn.lastRules)
	}
	var prog1 map[string]any
	_ = json.Unmarshal(got1.Progress, &prog1)
	if prog1["opportunities_found"] != float64(2) || prog1["opportunities_new"] != float64(2) || prog1["opportunities_cleared"] != float64(0) {
		t.Fatalf("run 1 progress = %+v", prog1)
	}
	cfg, _ := env.hyg.GetCheckConfig("svc-write", "dup-items")
	if cfg.LastRunAt.IsZero() || cfg.LastError != "" || cfg.LastJobID != j1.ID {
		t.Fatalf("config after run 1 = %+v", cfg)
	}

	// Apply fp1 and dismiss fp2, then run 2 detects fp1, fp2, and a new fp3.
	opps := env.hyg.ListOpportunities(hygiene.OpportunityFilter{Service: "svc-write", CheckID: "dup-items"})
	var opp1, opp2 shared.CleanupOpportunity
	for _, o := range opps {
		if o.Fingerprint == "fp1" {
			opp1 = o
		} else if o.Fingerprint == "fp2" {
			opp2 = o
		}
	}
	if _, err := env.hyg.ClaimOpportunityApplying(opp1.ID, opp1.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := env.hyg.MarkOpportunityApplied(opp1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.hyg.DismissOpportunity(opp2.ID); err != nil {
		t.Fatal(err)
	}

	env.now = env.now.Add(time.Minute)
	detected = []shared.CleanupOpportunity{
		{Fingerprint: "fp1", Summary: "Dup 1"},
		{Fingerprint: "fp2", Summary: "Dup 2"},
		{Fingerprint: "fp3", Summary: "Dup 3"},
	}
	j2, err := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	if err != nil {
		t.Fatal(err)
	}
	env.worker.RunOnce(context.Background(), "w1")
	got2, _ := env.store.GetByID(j2.ID)
	var prog2 map[string]any
	_ = json.Unmarshal(got2.Progress, &prog2)
	if prog2["opportunities_found"] != float64(1) || prog2["opportunities_new"] != float64(1) || prog2["opportunities_cleared"] != float64(0) {
		t.Fatalf("run 2 progress = %+v", prog2)
	}
	// Verify fp1 stayed applied, fp2 stayed dismissed, fp3 is pending.
	if cur, _ := env.hyg.GetOpportunity(opp1.ID); cur.Status != shared.HygieneStatusApplied {
		t.Fatalf("applied opp clobbered: %+v", cur)
	}
	if cur, _ := env.hyg.GetOpportunity(opp2.ID); cur.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismissed opp resurrected: %+v", cur)
	}

	// Run 3 detects nothing -> vanished pending fp3 pruned (cleared=1), applied/dismissed preserved.
	env.now = env.now.Add(time.Minute)
	detected = nil
	j3, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w1")
	got3, _ := env.store.GetByID(j3.ID)
	var prog3 map[string]any
	_ = json.Unmarshal(got3.Progress, &prog3)
	if prog3["opportunities_found"] != float64(0) || prog3["opportunities_new"] != float64(0) || prog3["opportunities_cleared"] != float64(1) {
		t.Fatalf("run 3 progress = %+v", prog3)
	}
	if cur, _ := env.hyg.GetOpportunity(opp1.ID); cur.Status != shared.HygieneStatusApplied {
		t.Fatalf("applied opp lost after clear: %+v", cur)
	}
	if cur, _ := env.hyg.GetOpportunity(opp2.ID); cur.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismissed opp lost after clear: %+v", cur)
	}

	// Disabled check is skipped without calling DetectHygiene.
	_, _ = env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc-write", CheckID: "dup-items", Enabled: false,
	})
	callsBefore := conn.detectCalls
	env.now = env.now.Add(time.Minute)
	j4, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w1")
	got4, _ := env.store.GetByID(j4.ID)
	var prog4 map[string]any
	_ = json.Unmarshal(got4.Progress, &prog4)
	if got4.State != SyncJobSucceeded || prog4["skipped"] != true || conn.detectCalls != callsBefore {
		t.Fatalf("disabled check must skip without detecting: state=%s prog=%+v calls=%d (was %d)",
			got4.State, prog4, conn.detectCalls, callsBefore)
	}
}

func TestHygieneCheckRunner_ErrorClassificationAndRetryAfter(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	if _, err := env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc-write", CheckID: "dup-items", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. shared.HygieneRetryAfter (connector-side 429) honored precisely.
	attempt := 0
	conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
		attempt++
		if attempt == 1 {
			return nil, &shared.HygieneRetryAfter{
				Err:   errors.New("429 rate limit for alice@example.com Bearer supersecret99"),
				After: 75 * time.Second,
			}
		}
		return []shared.CleanupOpportunity{{Fingerprint: "fp-ok", Summary: "Recovered"}}, nil
	}
	j1, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w1")
	after1, _ := env.store.GetByID(j1.ID)
	if after1.State != SyncJobQueued || after1.LastErrorClass != SyncErrorClassRetry {
		t.Fatalf("after HygieneRetryAfter = %s/%s", after1.State, after1.LastErrorClass)
	}
	if delta := after1.NextRunAt.Sub(env.now); delta != 75*time.Second {
		t.Fatalf("next_run_at delta = %v, want 75s", delta)
	}
	// Error summary on job and config must be redacted.
	if strings.Contains(after1.LastError, "alice@example.com") || strings.Contains(after1.LastError, "supersecret99") {
		t.Fatalf("unredacted job last_error: %q", after1.LastError)
	}
	cfg, _ := env.hyg.GetCheckConfig("svc-write", "dup-items")
	if strings.Contains(cfg.LastError, "alice@example.com") || strings.Contains(cfg.LastError, "supersecret99") {
		t.Fatalf("unredacted cfg last_error: %q", cfg.LastError)
	}

	// Advance past Retry-After and succeed.
	env.now = env.now.Add(76 * time.Second)
	env.worker.RunOnce(context.Background(), "w1")
	ok1, _ := env.store.GetByID(j1.ID)
	if ok1.State != SyncJobSucceeded {
		t.Fatalf("retry state = %s err=%s", ok1.State, ok1.LastError)
	}
	cfg, _ = env.hyg.GetCheckConfig("svc-write", "dup-items")
	if cfg.LastError != "" {
		t.Fatalf("last_error not cleared after recovery: %q", cfg.LastError)
	}

	// 2. Direct SyncRetryAfter also honored.
	env.now = env.now.Add(time.Minute)
	conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
		return nil, &SyncRetryAfter{Err: errors.New("429 quota"), After: 120 * time.Second}
	}
	j2, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w1")
	after2, _ := env.store.GetByID(j2.ID)
	if after2.State != SyncJobQueued || after2.NextRunAt.Sub(env.now) != 120*time.Second {
		t.Fatalf("SyncRetryAfter state=%s delta=%v", after2.State, after2.NextRunAt.Sub(env.now))
	}
	_, _ = env.store.Cancel(j2.ID)

	// 3. Terminal errors park immediately on attempt 1.
	terminalCases := []struct {
		name    string
		service string
		checkID string
		detect  error
	}{
		{"unauthorized", "svc-write", "dup-items", kinds.ErrUnauthorized},
		{"unknown-service", "missing-svc", "dup-items", nil},
		{"unknown-check", "svc-write", "no-such-check", nil},
		{"unsupported-connector", "svc-plain", "dup-items", nil},
	}
	// Add blocked service with hygiene provider.
	env.addSimpleConnector("svc-blocked", shared.HygieneCheckSpec{ID: "chk", Kind: "records", Label: "Blocked"})
	env.host.services["svc-blocked"] = fixtureService{Name: "Blocked", Action: "block"}
	terminalCases = append(terminalCases, struct {
		name    string
		service string
		checkID string
		detect  error
	}{"blocked-service", "svc-blocked", "chk", nil})

	for i, tc := range terminalCases {
		t.Run(tc.name, func(t *testing.T) {
			env.now = env.now.Add(time.Duration(i+1) * time.Minute)
			if tc.detect != nil {
				conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
					return nil, tc.detect
				}
			}
			job, err := EnqueueHygieneCheck(env.store, "records", tc.service, tc.checkID)
			if err != nil {
				t.Fatal(err)
			}
			env.worker.RunOnce(context.Background(), "w1")
			got, _ := env.store.GetByID(job.ID)
			if got.State != SyncJobFailed || got.LastErrorClass != SyncErrorClassTerminal || got.Attempts != 1 {
				t.Fatalf("%s: state=%s class=%s attempts=%d err=%s",
					tc.name, got.State, got.LastErrorClass, got.Attempts, got.LastError)
			}
		})
	}
}

func TestHygieneApplyRunner_SuccessCacheInvalidationAndAudit(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	conn.applyFn = func(_ context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{
			Applied:     true,
			Message:     "merged",
			ModifiedIDs: []string{"r1", "r2"},
		}, nil
	}

	opp, err := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-apply-1", Summary: "Merge r2 into r1",
		ActionPayload: map[string]any{"secret_note": "sensitive-payload-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Admin approval claims to applying and enqueues hygiene_apply.
	claimed, err := env.hyg.ClaimOpportunityApplying(opp.ID, opp.Revision)
	if err != nil {
		t.Fatal(err)
	}
	job, err := EnqueueHygieneApply(env.store, "records", claimed, false)
	if err != nil {
		t.Fatal(err)
	}
	if job.IdempotencyKey != syncJobIdempotencyKey("records", SyncJobTypeHygieneApply, "svc-write", "opp:"+opp.ID) {
		t.Fatalf("idempotency key = %q", job.IdempotencyKey)
	}
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected apply job to run")
	}
	done, _ := env.store.GetByID(job.ID)
	if done.State != SyncJobSucceeded {
		t.Fatalf("apply job = %s err=%s", done.State, done.LastError)
	}
	cur, _ := env.hyg.GetOpportunity(opp.ID)
	if cur.Status != shared.HygieneStatusApplied || cur.Error != "" || cur.ResolvedAt.IsZero() {
		t.Fatalf("opp after apply = %+v", cur)
	}
	if len(env.host.invalidatedKinds) != 1 || env.host.invalidatedKinds[0] != "records" {
		t.Fatalf("invalidatedKinds = %v, want [records]", env.host.invalidatedKinds)
	}
	if len(env.host.invalidatedServices) != 1 || env.host.invalidatedServices[0] != "svc-write" {
		t.Fatalf("invalidatedServices = %v, want [svc-write]", env.host.invalidatedServices)
	}
	if len(env.host.syncAudits) != 1 || env.host.syncAudits[0].action != "hygiene.apply.completed" ||
		!env.host.syncAudits[0].allowed || env.host.syncAudits[0].target != "svc-write/dup-items" {
		t.Fatalf("syncAudits = %+v", env.host.syncAudits)
	}

	// Also verify internal invocation from pending status works cleanly.
	opp2, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-apply-2", Summary: "Internal apply",
	})
	env.now = env.now.Add(time.Minute)
	job2, _ := EnqueueHygieneApply(env.store, "records", opp2, false)
	env.worker.RunOnce(context.Background(), "w1")
	done2, _ := env.store.GetByID(job2.ID)
	cur2, _ := env.hyg.GetOpportunity(opp2.ID)
	if done2.State != SyncJobSucceeded || cur2.Status != shared.HygieneStatusApplied {
		t.Fatalf("internal pending apply: job=%s opp=%+v", done2.State, cur2)
	}
}

func TestHygieneApplyRunner_RetryExhaustedTerminalAndReadOnly(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})

	// 1. Retryable error keeps opportunity applying while retrying, then fails on exhausted attempts.
	attempts := 0
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		attempts++
		if attempts == 1 {
			return shared.HygieneApplyResult{}, &shared.HygieneRetryAfter{
				Err:   errors.New("503 upstream timeout for alice@example.com token=topsecret123"),
				After: 40 * time.Second,
			}
		}
		return shared.HygieneApplyResult{}, errors.New("503 still down")
	}

	opp, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-retry-1", Summary: "Retry me",
	})
	claimed, _ := env.hyg.ClaimOpportunityApplying(opp.ID, opp.Revision)
	enq := SyncEnqueue{
		Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
		EntityKey: "opp:" + claimed.ID, MaxAttempts: 2,
		Payload: map[string]any{"opportunity_id": claimed.ID},
	}
	j1, err := env.store.Enqueue(enq)
	if err != nil {
		t.Fatal(err)
	}
	env.worker.RunOnce(context.Background(), "w1")
	mid, _ := env.store.GetByID(j1.ID)
	curMid, _ := env.hyg.GetOpportunity(opp.ID)
	if mid.State != SyncJobQueued || mid.NextRunAt.Sub(env.now) != 40*time.Second {
		t.Fatalf("attempt 1 job = %s next_delta=%v", mid.State, mid.NextRunAt.Sub(env.now))
	}
	if curMid.Status != shared.HygieneStatusApplying || curMid.Error == "" ||
		strings.Contains(curMid.Error, "alice@example.com") || strings.Contains(curMid.Error, "topsecret123") {
		t.Fatalf("attempt 1 opp = %+v (must stay applying with redacted error)", curMid)
	}

	// Attempt 2 exhausts max_attempts=2 -> opp transitions to failed + audit hygiene.apply.failed.
	env.now = env.now.Add(41 * time.Second)
	env.worker.RunOnce(context.Background(), "w1")
	finalJob, _ := env.store.GetByID(j1.ID)
	curFinal, _ := env.hyg.GetOpportunity(opp.ID)
	if finalJob.State != SyncJobFailed || curFinal.Status != shared.HygieneStatusFailed || curFinal.Error == "" {
		t.Fatalf("exhausted: job=%s opp=%+v", finalJob.State, curFinal)
	}
	if len(env.host.syncAudits) != 1 || env.host.syncAudits[0].action != "hygiene.apply.failed" || env.host.syncAudits[0].allowed {
		t.Fatalf("expected failed sync audit, got %+v", env.host.syncAudits)
	}

	// 2. Terminal error fails immediately on attempt 1.
	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: revoked", kinds.ErrUnauthorized)
	}
	opp2, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-term-1", Summary: "Term fail",
	})
	claimed2, _ := env.hyg.ClaimOpportunityApplying(opp2.ID, opp2.Revision)
	j2, _ := EnqueueHygieneApply(env.store, "records", claimed2, false)
	env.worker.RunOnce(context.Background(), "w1")
	got2, _ := env.store.GetByID(j2.ID)
	cur2, _ := env.hyg.GetOpportunity(opp2.ID)
	if got2.State != SyncJobFailed || got2.LastErrorClass != SyncErrorClassTerminal || got2.Attempts != 1 || cur2.Status != shared.HygieneStatusFailed {
		t.Fatalf("terminal apply: job=%+v opp=%+v", got2, cur2)
	}

	// 3. Dynamic ErrHygieneReadOnly restores opportunity to pending.
	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{}, connectors.ErrHygieneReadOnly
	}
	opp3, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-ro-dyn", Summary: "Dynamic RO",
	})
	claimed3, _ := env.hyg.ClaimOpportunityApplying(opp3.ID, opp3.Revision)
	j3, _ := EnqueueHygieneApply(env.store, "records", claimed3, false)
	env.worker.RunOnce(context.Background(), "w1")
	got3, _ := env.store.GetByID(j3.ID)
	cur3, _ := env.hyg.GetOpportunity(opp3.ID)
	if got3.State != SyncJobFailed || got3.LastErrorClass != SyncErrorClassTerminal || cur3.Status != shared.HygieneStatusPending {
		t.Fatalf("dynamic RO: job=%+v opp=%+v", got3, cur3)
	}

	// 4. Dismissed opportunity fails terminally; already-applied succeeds idempotently without calling connector.
	conn.applyCalls = 0
	oppDis, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-dis", Summary: "Dismissed",
	})
	oppDis, _ = env.hyg.DismissOpportunity(oppDis.ID)
	env.now = env.now.Add(time.Minute)
	jDis, _ := EnqueueHygieneApply(env.store, "records", oppDis, false)
	env.worker.RunOnce(context.Background(), "w1")
	gotDis, _ := env.store.GetByID(jDis.ID)
	if gotDis.State != SyncJobFailed || conn.applyCalls != 0 {
		t.Fatalf("dismissed apply must fail terminally without calling connector: job=%s calls=%d", gotDis.State, conn.applyCalls)
	}

	// 5. Applied: false without RetryAfter fails terminally; with RetryAfter retries then fails on exhaustion.
	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{Applied: false, Message: "invalid upstream state"}, nil
	}
	oppNoApp, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-noapp", Summary: "Not applied",
	})
	cNoApp, _ := env.hyg.ClaimOpportunityApplying(oppNoApp.ID, oppNoApp.Revision)
	jNoApp, _ := EnqueueHygieneApply(env.store, "records", cNoApp, false)
	env.worker.RunOnce(context.Background(), "w1")
	gotNoApp, _ := env.store.GetByID(jNoApp.ID)
	curNoApp, _ := env.hyg.GetOpportunity(oppNoApp.ID)
	if gotNoApp.State != SyncJobFailed || curNoApp.Status != shared.HygieneStatusFailed || curNoApp.Error != "invalid upstream state" {
		t.Fatalf("applied=false terminal: job=%s opp=%+v", gotNoApp.State, curNoApp)
	}

	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{Applied: false, Message: "busy", RetryAfter: 10 * time.Second}, nil
	}
	oppBusy, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-busy", Summary: "Busy",
	})
	cBusy, _ := env.hyg.ClaimOpportunityApplying(oppBusy.ID, oppBusy.Revision)
	jBusy, _ := env.store.Enqueue(SyncEnqueue{
		Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
		EntityKey: "opp:" + cBusy.ID, MaxAttempts: 1,
		Payload: map[string]any{"opportunity_id": cBusy.ID},
	})
	env.worker.RunOnce(context.Background(), "w1")
	gotBusy, _ := env.store.GetByID(jBusy.ID)
	curBusy, _ := env.hyg.GetOpportunity(oppBusy.ID)
	if gotBusy.State != SyncJobFailed || curBusy.Status != shared.HygieneStatusFailed {
		t.Fatalf("applied=false exhausted: job=%s opp=%+v", gotBusy.State, curBusy)
	}

	// 6. Direct context cancellation mid-apply restores opportunity to pending.
	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(ctx context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		<-ctx.Done()
		return shared.HygieneApplyResult{}, ctx.Err()
	}
	oppCancel, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-ctx-cancel", Summary: "Cancel mid-flight",
	})
	cCancel, _ := env.hyg.ClaimOpportunityApplying(oppCancel.ID, oppCancel.Revision)
	runCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	_, err = (&hygieneApplyRunner{run: env.run}).Run(runCtx, SyncJob{
		ID: "j-ctx", Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
		Payload: json.RawMessage(`{"opportunity_id":"` + cCancel.ID + `"}`),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply err = %v", err)
	}
	if cur, _ := env.hyg.GetOpportunity(oppCancel.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("canceled mid-flight apply must restore pending: %+v", cur)
	}

	// 7. Service blocked during apply marks opportunity failed.
	env.now = env.now.Add(time.Minute)
	env.host.services["svc-write"] = fixtureService{Name: "Svc Write", Action: "block"}
	oppBlk, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-blk-apply", Summary: "Blocked apply",
	})
	cBlk, _ := env.hyg.ClaimOpportunityApplying(oppBlk.ID, oppBlk.Revision)
	jBlk, err := EnqueueHygieneApply(env.store, "records", cBlk, false)
	if err != nil || jBlk.ID == "" {
		t.Fatalf("enqueue blocked apply = (%+v,%v)", jBlk, err)
	}
	env.worker.RunOnce(context.Background(), "w1")
	if curBlk, _ := env.hyg.GetOpportunity(oppBlk.ID); curBlk.Status != shared.HygieneStatusFailed {
		t.Fatalf("blocked service apply must mark failed: %+v", curBlk)
	}
	env.host.services["svc-write"] = fixtureService{Name: "Svc Write", Action: "inject"}
}

func TestHygieneApplyRunner_IdempotentAlreadyApplied(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})

	// Case 1: connector returns ErrHygieneAlreadyApplied -> idempotent success.
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: payee already merged", shared.ErrHygieneAlreadyApplied)
	}
	opp1, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-idem-1", Summary: "Already merged",
	})
	c1, _ := env.hyg.ClaimOpportunityApplying(opp1.ID, opp1.Revision)
	j1, _ := EnqueueHygieneApply(env.store, "records", c1, false)
	env.worker.RunOnce(context.Background(), "w1")
	got1, _ := env.store.GetByID(j1.ID)
	cur1, _ := env.hyg.GetOpportunity(opp1.ID)
	if got1.State != SyncJobSucceeded || cur1.Status != shared.HygieneStatusApplied {
		t.Fatalf("ErrHygieneAlreadyApplied: job=%s opp=%+v", got1.State, cur1)
	}

	// Case 2: connector returns Applied: false, AlreadyApplied: true -> idempotent success.
	env.now = env.now.Add(time.Minute)
	conn.applyFn = func(_ context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{Applied: false, AlreadyApplied: true, Message: "already deleted"}, nil
	}
	opp2, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-idem-2", Summary: "Already deleted",
	})
	c2, _ := env.hyg.ClaimOpportunityApplying(opp2.ID, opp2.Revision)
	j2, _ := EnqueueHygieneApply(env.store, "records", c2, false)
	env.worker.RunOnce(context.Background(), "w1")
	got2, _ := env.store.GetByID(j2.ID)
	cur2, _ := env.hyg.GetOpportunity(opp2.ID)
	if got2.State != SyncJobSucceeded || cur2.Status != shared.HygieneStatusApplied {
		t.Fatalf("AlreadyApplied=true: job=%s opp=%+v", got2.State, cur2)
	}

	// Case 3: duplicate job against already-applied opp succeeds idempotently without calling connector.
	env.now = env.now.Add(time.Minute)
	callsBefore := conn.applyCalls
	j3, _ := EnqueueHygieneApply(env.store, "records", cur2, false)
	env.worker.RunOnce(context.Background(), "w1")
	got3, _ := env.store.GetByID(j3.ID)
	if got3.State != SyncJobSucceeded || conn.applyCalls != callsBefore {
		t.Fatalf("already-applied row: job=%s calls=%d (want %d)", got3.State, conn.applyCalls, callsBefore)
	}
}

func TestHygieneApplyRunner_BoundedMultiStepChainAndRestartResume(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})

	var seenCursors []string
	conn.applyFn = func(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		cur := shared.HygieneApplyCursor(ctx)
		seenCursors = append(seenCursors, cur)
		if cur == "" {
			return shared.HygieneApplyResult{
				Applied:     true,
				Done:        false,
				NextCursor:  "cursor-batch-2",
				RetryAfter:  30 * time.Second,
				ModifiedIDs: []string{"id-1"},
				Message:     "batch 1 done",
			}, nil
		}
		if cur != "cursor-batch-2" {
			return shared.HygieneApplyResult{}, fmt.Errorf("unexpected cursor %q", cur)
		}
		// ActionPayload must stay untouched (revision preserved).
		if _, mutated := opp.ActionPayload["cursor"]; mutated {
			return shared.HygieneApplyResult{}, errors.New("action payload was mutated with cursor")
		}
		return shared.HygieneApplyResult{
			Applied:     true,
			Done:        true,
			ModifiedIDs: []string{"id-2"},
			Message:     "batch 2 done",
		}, nil
	}

	opp, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-chain", Summary: "Long cleanup",
		ActionPayload: map[string]any{"target": "keep"},
	})
	claimed, _ := env.hyg.ClaimOpportunityApplying(opp.ID, opp.Revision)
	job, _ := EnqueueHygieneApply(env.store, "records", claimed, false)

	// Step 1: runs first batch, chains with cursor-batch-2 and 30s Retry-After.
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("step 1 must run")
	}
	after1, _ := env.store.GetByID(job.ID)
	cur1, _ := env.hyg.GetOpportunity(opp.ID)
	if after1.State != SyncJobQueued || after1.NextRunAt.Sub(env.now) != 30*time.Second {
		t.Fatalf("after step 1: state=%s next_delta=%v", after1.State, after1.NextRunAt.Sub(env.now))
	}
	if cur1.Status != shared.HygieneStatusApplying {
		t.Fatalf("opp should stay applying mid-chain, got %s", cur1.Status)
	}
	p1 := ParseHygieneApplyPayload(after1.Payload)
	if p1.Cursor != "cursor-batch-2" || len(p1.ModifiedIDs) != 1 || p1.ModifiedIDs[0] != "id-1" {
		t.Fatalf("chained payload = %+v", p1)
	}

	// Simulate process restart: reclaim all running jobs, advance clock past Retry-After, run step 2.
	if _, err := env.store.ReclaimAllRunning(); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(31 * time.Second)
	if !env.worker.RunOnce(context.Background(), "w2") {
		t.Fatal("step 2 must run after restart")
	}
	after2, _ := env.store.GetByID(job.ID)
	cur2, _ := env.hyg.GetOpportunity(opp.ID)
	if after2.State != SyncJobSucceeded || cur2.Status != shared.HygieneStatusApplied {
		t.Fatalf("after step 2: job=%s opp=%+v", after2.State, cur2)
	}
	if len(seenCursors) != 2 || seenCursors[0] != "" || seenCursors[1] != "cursor-batch-2" {
		t.Fatalf("seenCursors = %v", seenCursors)
	}
	var prog map[string]any
	_ = json.Unmarshal(after2.Progress, &prog)
	if prog["modified_count"] != float64(2) {
		t.Fatalf("final progress = %+v, want modified_count=2", prog)
	}
	if len(env.host.invalidatedKinds) != 1 || len(env.host.invalidatedServices) != 1 {
		t.Fatalf("caches must be invalidated once at completion: kinds=%v svcs=%v", env.host.invalidatedKinds, env.host.invalidatedServices)
	}
}

func TestHygieneApplyRunner_DryRun(t *testing.T) {
	env := newHygieneTestEnv(t, nil)

	// 1. Plan-only connector (no HygieneDryRunner): never calls ApplyHygiene.
	planConn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	opp1, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-dry-1", Summary: "Dry plan", ActionLabel: "Merge r2 into r1",
		Items: []shared.HygieneItemRef{{ID: "r1", Label: "A"}, {ID: "r2", Label: "B"}},
	})
	jobDry1, err := EnqueueHygieneApply(env.store, "records", opp1, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(jobDry1.IdempotencyKey, "opp:"+opp1.ID+":dry_run") {
		t.Fatalf("dry-run idempotency key = %q", jobDry1.IdempotencyKey)
	}
	env.worker.RunOnce(context.Background(), "w1")
	gotDry1, _ := env.store.GetByID(jobDry1.ID)
	curDry1, _ := env.hyg.GetOpportunity(opp1.ID)
	var prog1 map[string]any
	_ = json.Unmarshal(gotDry1.Progress, &prog1)
	if gotDry1.State != SyncJobSucceeded || prog1["dry_run"] != true || prog1["would_apply"] != true || prog1["would_modify"] != float64(2) {
		t.Fatalf("plan-only dry-run: state=%s prog=%+v", gotDry1.State, prog1)
	}
	if planConn.applyCalls != 0 || curDry1.Status != shared.HygieneStatusPending {
		t.Fatalf("dry-run mutated upstream or status: applyCalls=%d opp=%+v", planConn.applyCalls, curDry1)
	}
	if len(env.host.invalidatedKinds) != 0 || len(env.host.invalidatedServices) != 0 || len(env.host.syncAudits) != 0 {
		t.Fatalf("dry-run must not invalidate caches or audit real apply: kinds=%v svcs=%v audits=%+v",
			env.host.invalidatedKinds, env.host.invalidatedServices, env.host.syncAudits)
	}

	// 2. Connector implementing HygieneDryRunner: invokes DryRunHygiene, never ApplyHygiene.
	dryStep := 0
	dryConn := &stubHygieneDryConnector{
		stubHygieneConnector: stubHygieneConnector{
			specs: []shared.HygieneCheckSpec{{ID: "dry-check", Service: "svc-other", Kind: "records", Label: "Dry", CanApply: true}},
			applyFn: func(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
				t.Fatal("ApplyHygiene must never be called during dry_run")
				return shared.HygieneApplyResult{}, nil
			},
			dryRunFn: func(ctx context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
				dryStep++
				if dryStep == 1 {
					return shared.HygieneApplyResult{
						Applied:     true,
						Done:        false,
						NextCursor:  "dry-cur-2",
						RetryAfter:  5 * time.Second,
						ModifiedIDs: []string{"r1"},
						Message:     "dry page 1",
					}, nil
				}
				if shared.HygieneApplyCursor(ctx) != "dry-cur-2" {
					return shared.HygieneApplyResult{}, fmt.Errorf("bad dry cursor %q", shared.HygieneApplyCursor(ctx))
				}
				return shared.HygieneApplyResult{
					Applied:     true,
					Done:        true,
					ModifiedIDs: []string{"r2"},
					Message:     "dry validated 2 merges",
				}, nil
			},
		},
	}
	env.addConnector("svc-other", dryConn)
	opp2, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-other", Kind: "records", CheckID: "dry-check",
		Fingerprint: "fp-dry-2", Summary: "Dry connector",
	})
	jobDry2, _ := EnqueueHygieneApply(env.store, "records", opp2, true)
	env.worker.RunOnce(context.Background(), "w1")
	env.now = env.now.Add(6 * time.Second)
	env.worker.RunOnce(context.Background(), "w1")
	gotDry2, _ := env.store.GetByID(jobDry2.ID)
	curDry2, _ := env.hyg.GetOpportunity(opp2.ID)
	var prog2 map[string]any
	_ = json.Unmarshal(gotDry2.Progress, &prog2)
	if gotDry2.State != SyncJobSucceeded || dryConn.dryRunCalls != 2 || dryConn.applyCalls != 0 ||
		curDry2.Status != shared.HygieneStatusPending || prog2["would_modify"] != float64(2) {
		t.Fatalf("HygieneDryRunner dry-run: state=%s dryCalls=%d applyCalls=%d opp=%+v prog=%+v",
			gotDry2.State, dryConn.dryRunCalls, dryConn.applyCalls, curDry2, prog2)
	}

	// 3. Dry-run on applied or dismissed opportunity fails terminally without mutating.
	_, _ = env.hyg.ClaimOpportunityApplying(opp2.ID, opp2.Revision)
	_, _ = env.hyg.MarkOpportunityApplied(opp2.ID)
	env.now = env.now.Add(time.Minute)
	jDryApp, _ := EnqueueHygieneApply(env.store, "records", curDry2, true)
	env.worker.RunOnce(context.Background(), "w1")
	if got, _ := env.store.GetByID(jDryApp.ID); got.State != SyncJobFailed {
		t.Fatalf("dry-run on applied opp must fail: %s", got.State)
	}
}

func TestHygieneSync_PauseResumeIdempotencyAndSchedule(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	connA := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-a", Kind: "records", Label: "Dup A", CanApply: true,
	})
	connB := env.addSimpleConnector("svc-other", shared.HygieneCheckSpec{
		ID: "dup-b", Kind: "records", Label: "Dup B", CanApply: true,
	})

	// 1. Schedule arming, firing, idempotency, and disarming.
	// Disabled check creates no schedule row.
	if _, armed, err := env.sched.SyncHygieneCheckSchedule("records", "Dup A", "svc-write", "dup-a", false, 3600); err != nil || armed {
		t.Fatalf("disabled arm = (%v,%v), want (false,nil)", armed, err)
	}
	if len(env.sched.List()) != 0 {
		t.Fatalf("defaults must stay disabled, got schedules: %+v", env.sched.List())
	}

	// Enable with every_seconds=3600 -> arms schedule row.
	sc, armed, err := env.sched.SyncHygieneCheckSchedule("records", "Dup A", "svc-write", "dup-a", true, 3600)
	if err != nil || !armed || !sc.Enabled || sc.JobType != SyncJobTypeHygieneCheck || sc.EntityKey != "dup-a" {
		t.Fatalf("enabled arm = (%+v,%v,%v)", sc, armed, err)
	}

	// Pause svc-write -> scheduled scan enqueued while paused lands in paused state.
	if err := env.store.Pause("svc-write", "maintenance"); err != nil {
		t.Fatal(err)
	}
	env.worker.enqueueDueSchedules(env.now)
	pausedJobs := env.store.List(SyncFilter{Service: "svc-write"})
	if len(pausedJobs) != 1 || pausedJobs[0].State != SyncJobPaused || pausedJobs[0].JobType != SyncJobTypeHygieneCheck {
		t.Fatalf("scheduled job under service pause = %+v", pausedJobs)
	}
	// Firing schedule again while paused/queued does NOT stack duplicate scans.
	// Force schedule due again to test idempotency directly.
	_, _ = env.store.db.Exec(`UPDATE sync_schedules SET next_run_at=? WHERE id=?`, formatSyncTime(env.now), sc.ID)
	env.worker.enqueueDueSchedules(env.now)
	if got := len(env.store.List(SyncFilter{Service: "svc-write"})); got != 1 {
		t.Fatalf("overlapping schedule ticks duplicated jobs: %d", got)
	}

	// Another service (svc-other) is NOT paused and still runs normally.
	_, _ = env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{Service: "svc-other", CheckID: "dup-b", Enabled: true})
	jB, _ := EnqueueHygieneCheck(env.store, "records", "svc-other", "dup-b")
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("unpaused service job must run")
	}
	gotB, _ := env.store.GetByID(jB.ID)
	if gotB.State != SyncJobSucceeded || connB.detectCalls != 1 || connA.detectCalls != 0 {
		t.Fatalf("pause leaked across services: B=%s callsB=%d callsA=%d", gotB.State, connB.detectCalls, connA.detectCalls)
	}

	// Resume svc-write -> paused job executes.
	if err := env.store.Resume("svc-write"); err != nil {
		t.Fatal(err)
	}
	_, _ = env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{Service: "svc-write", CheckID: "dup-a", Enabled: true})
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("resumed job must run")
	}
	if connA.detectCalls != 1 {
		t.Fatalf("connA detectCalls after resume = %d, want 1", connA.detectCalls)
	}

	// Idempotency of manual EnqueueHygieneCheck: calling twice while queued returns same ID.
	env.now = env.now.Add(time.Minute)
	ja1, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-a")
	ja2, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-a")
	if ja1.ID != ja2.ID {
		t.Fatalf("duplicate EnqueueHygieneCheck created two rows: %s vs %s", ja1.ID, ja2.ID)
	}

	// Disarming via every_seconds=0 removes the schedule row.
	if _, armed, err := env.sched.SyncHygieneCheckSchedule("records", "Dup A", "svc-write", "dup-a", true, 0); err != nil || armed {
		t.Fatalf("every_seconds=0 disarm = (%v,%v)", armed, err)
	}
	if len(env.sched.List()) != 0 {
		t.Fatalf("schedule row must be removed when every_seconds=0: %+v", env.sched.List())
	}
	// Re-arm then disable check -> removes schedule row.
	if _, armed, _ := env.sched.SyncHygieneCheckSchedule("records", "Dup A", "svc-write", "dup-a", true, 1800); !armed {
		t.Fatal("re-arm failed")
	}
	if _, armed, err := env.sched.SyncHygieneCheckSchedule("records", "Dup A", "svc-write", "dup-a", false, 1800); err != nil || armed {
		t.Fatalf("disable disarm = (%v,%v)", armed, err)
	}
	if len(env.sched.List()) != 0 {
		t.Fatalf("schedule row must be removed on disable: %+v", env.sched.List())
	}

	// Global pause holds hygiene_apply across services until resumed.
	oppA, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-a", Fingerprint: "fp-p", Summary: "P",
	})
	cA, _ := env.hyg.ClaimOpportunityApplying(oppA.ID, oppA.Revision)
	if err := env.store.Pause(SyncPauseScopeGlobal, "global maintenance"); err != nil {
		t.Fatal(err)
	}
	jApp, _ := EnqueueHygieneApply(env.store, "records", cA, false)
	if jApp.State != SyncJobPaused {
		t.Fatalf("apply job under global pause = %s, want paused", jApp.State)
	}
	if env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("no job may run under global pause")
	}
	if err := env.store.Resume(SyncPauseScopeGlobal); err != nil {
		t.Fatal(err)
	}
	// Drain the earlier queued check job and then the apply job.
	for env.worker.RunOnce(context.Background(), "w1") {
	}
	gotApp, _ := env.store.GetByID(jApp.ID)
	if gotApp.State != SyncJobSucceeded {
		t.Fatalf("apply job after global resume = %s err=%s", gotApp.State, gotApp.LastError)
	}
}

func TestHygieneSync_MetricsCancelAndValidationErrors(t *testing.T) {
	prom := &recordingSyncMetrics{}
	env := newHygieneTestEnv(t, prom)

	started := make(chan struct{})
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
		return []shared.CleanupOpportunity{{Fingerprint: "fp-m1", Summary: "Dup 1"}}, nil
	}
	conn.applyFn = func(ctx context.Context, _ shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		close(started)
		<-ctx.Done()
		return shared.HygieneApplyResult{}, ctx.Err()
	}
	_, _ = env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{Service: "svc-write", CheckID: "dup-items", Enabled: true})

	jChk, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w1")
	if jChk.ID == "" || len(prom.jobs) == 0 || prom.jobs[0].jobType != SyncJobTypeHygieneCheck || prom.jobs[0].state != SyncJobSucceeded {
		t.Fatalf("check metric = %+v", prom.jobs)
	}

	// Canceling an in-flight apply job restores opportunity back to pending.
	opps := env.hyg.ListOpportunities(hygiene.OpportunityFilter{Service: "svc-write"})
	if len(opps) != 1 {
		t.Fatalf("opps = %+v", opps)
	}
	claimed, _ := env.hyg.ClaimOpportunityApplying(opps[0].ID, opps[0].Revision)
	jApp, _ := EnqueueHygieneApply(env.store, "records", claimed, false)

	done := make(chan struct{})
	go func() {
		defer close(done)
		env.worker.RunOnce(context.Background(), "w1")
	}()
	<-started
	_, _ = env.store.Cancel(jApp.ID)
	if !env.worker.CancelJob(jApp.ID) {
		t.Fatal("CancelJob must cancel in-flight apply")
	}
	<-done

	gotApp, _ := env.store.GetByID(jApp.ID)
	curOpp, _ := env.hyg.GetOpportunity(opps[0].ID)
	if gotApp.State != SyncJobCanceled || curOpp.Status != shared.HygieneStatusPending {
		t.Fatalf("canceled apply: job=%s opp=%+v (want canceled + pending)", gotApp.State, curOpp)
	}

	// Error / guard coverage.
	if _, err := EnqueueHygieneCheck(nil, "records", "s", "c"); !errors.Is(err, ErrSyncQueueDisabled) {
		t.Fatalf("nil queue check = %v", err)
	}
	if _, err := EnqueueHygieneCheck(env.store, "records", "", "c"); err == nil {
		t.Fatal("expected error for missing service")
	}
	if _, err := EnqueueHygieneApply(nil, "records", shared.CleanupOpportunity{ID: "x", Service: "s"}, false); !errors.Is(err, ErrSyncQueueDisabled) {
		t.Fatalf("nil queue apply = %v", err)
	}
	if _, err := EnqueueHygieneApply(env.store, "records", shared.CleanupOpportunity{}, false); err == nil {
		t.Fatal("expected error for empty opportunity")
	}
	if got := ParseHygieneApplyPayload(json.RawMessage(`{"opportunity_id":" opp1 ","dry_run":true}`)); got.OpportunityID != "opp1" || !got.DryRun {
		t.Fatalf("ParseHygieneApplyPayload = %+v", got)
	}
	if got := ParseHygieneApplyPayload(nil); got.OpportunityID != "" {
		t.Fatalf("ParseHygieneApplyPayload(nil) = %+v", got)
	}
	// Bad JSON payloads fail terminally.
	if _, err := (&hygieneCheckRunner{run: env.run}).Run(context.Background(), SyncJob{Payload: json.RawMessage(`{bad`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("bad check payload = %v", err)
	}
	if _, err := (&hygieneCheckRunner{}).Run(context.Background(), SyncJob{}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("nil check runner = %v", err)
	}
	if _, err := (&hygieneApplyRunner{run: env.run}).Run(context.Background(), SyncJob{Payload: json.RawMessage(`{bad`)}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("bad apply payload = %v", err)
	}
	if _, err := (&hygieneApplyRunner{}).Run(context.Background(), SyncJob{}); !errors.Is(err, ErrSyncTerminal) {
		t.Fatalf("nil apply runner = %v", err)
	}
}

type recordedSyncJobMetric struct {
	jobType string
	service string
	state   string
}

type recordingSyncMetrics struct {
	jobs []recordedSyncJobMetric
}

func (m *recordingSyncMetrics) ObserveSyncJob(jobType, service, state string, _ time.Duration) {
	m.jobs = append(m.jobs, recordedSyncJobMetric{jobType: jobType, service: service, state: state})
}
func (m *recordingSyncMetrics) ObserveSyncRetry(string, string)         {}
func (m *recordingSyncMetrics) SetSyncQueueDepth(SyncCounts)           {}
func (m *recordingSyncMetrics) NoteSyncSuccess(string, string, time.Time) {}
