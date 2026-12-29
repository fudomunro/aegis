package syncjobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	// Admin approval atomically claims to applying and enqueues hygiene_apply.
	claimed, job, err := ApproveAndEnqueueHygieneApply(env.hyg, env.store, "records", opp, opp.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Status != shared.HygieneStatusApplying {
		t.Fatalf("claimed status = %s, want applying", claimed.Status)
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

	// Verify unapproved pending opportunity is NEVER claimed by the runner.
	opp2, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-apply-2", Summary: "Unapproved pending",
	})
	env.now = env.now.Add(time.Minute)
	stepUnapp, errUnapp := (&hygieneApplyRunner{run: env.run}).Run(context.Background(), SyncJob{
		ID: "j-unapp", Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
		Payload: json.RawMessage(`{"opportunity_id":"` + opp2.ID + `","revision":"` + opp2.Revision + `"}`),
	})
	if !errors.Is(errUnapp, ErrSyncTerminal) || stepUnapp.Done {
		t.Fatalf("pending opp must not be claimed by runner: step=%+v err=%v", stepUnapp, errUnapp)
	}
	if cur2, _ := env.hyg.GetOpportunity(opp2.ID); cur2.Status != shared.HygieneStatusPending {
		t.Fatalf("pending opp status mutated: %+v", cur2)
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
		EntityKey: "opp:" + claimed.ID, MaxAttempts: 2, approved: true,
		Payload: map[string]any{"opportunity_id": claimed.ID, "revision": claimed.Revision},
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
	j2, _ := EnqueueHygieneApply(env.store, "records", claimed2, claimed2.Revision, false)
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
	j3, _ := EnqueueHygieneApply(env.store, "records", claimed3, claimed3.Revision, false)
	env.worker.RunOnce(context.Background(), "w1")
	got3, _ := env.store.GetByID(j3.ID)
	cur3, _ := env.hyg.GetOpportunity(opp3.ID)
	if got3.State != SyncJobFailed || got3.LastErrorClass != SyncErrorClassTerminal || cur3.Status != shared.HygieneStatusPending {
		t.Fatalf("dynamic RO: job=%+v opp=%+v", got3, cur3)
	}

	// 4. Dismissed opportunity fails terminally; missing revision fails terminally without calling connector.
	conn.applyCalls = 0
	oppDis, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-dis", Summary: "Dismissed",
	})
	oppDis, _ = env.hyg.DismissOpportunity(oppDis.ID)
	env.now = env.now.Add(time.Minute)
	jDis, _ := EnqueueHygieneApply(env.store, "records", oppDis, oppDis.Revision, false)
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
	jNoApp, _ := EnqueueHygieneApply(env.store, "records", cNoApp, cNoApp.Revision, false)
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
		EntityKey: "opp:" + cBusy.ID, MaxAttempts: 1, approved: true,
		Payload: map[string]any{"opportunity_id": cBusy.ID, "revision": cBusy.Revision},
	})
	env.worker.RunOnce(context.Background(), "w1")
	gotBusy, _ := env.store.GetByID(jBusy.ID)
	curBusy, _ := env.hyg.GetOpportunity(oppBusy.ID)
	if gotBusy.State != SyncJobFailed || curBusy.Status != shared.HygieneStatusFailed {
		t.Fatalf("applied=false exhausted: job=%s opp=%+v", gotBusy.State, curBusy)
	}

	// 6. Context cancellation mid-apply keeps opportunity in applying (shutdown/lease loss must not restore pending).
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
		Payload: json.RawMessage(`{"opportunity_id":"` + cCancel.ID + `","revision":"` + cCancel.Revision + `"}`),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply err = %v", err)
	}
	if cur, _ := env.hyg.GetOpportunity(oppCancel.ID); cur.Status != shared.HygieneStatusApplying {
		t.Fatalf("shutdown/canceled mid-flight apply must stay applying, got %+v", cur)
	}

	// 7. Service blocked during apply marks opportunity failed.
	env.now = env.now.Add(time.Minute)
	env.host.services["svc-write"] = fixtureService{Name: "Svc Write", Action: "block"}
	oppBlk, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-blk-apply", Summary: "Blocked apply",
	})
	cBlk, _ := env.hyg.ClaimOpportunityApplying(oppBlk.ID, oppBlk.Revision)
	jBlk, err := EnqueueHygieneApply(env.store, "records", cBlk, cBlk.Revision, false)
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
	j1, _ := EnqueueHygieneApply(env.store, "records", c1, c1.Revision, false)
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
	j2, _ := EnqueueHygieneApply(env.store, "records", c2, c2.Revision, false)
	env.worker.RunOnce(context.Background(), "w1")
	got2, _ := env.store.GetByID(j2.ID)
	cur2, _ := env.hyg.GetOpportunity(opp2.ID)
	if got2.State != SyncJobSucceeded || cur2.Status != shared.HygieneStatusApplied {
		t.Fatalf("AlreadyApplied=true: job=%s opp=%+v", got2.State, cur2)
	}

	// Case 3: duplicate job against already-applied opp succeeds idempotently without calling connector.
	env.now = env.now.Add(time.Minute)
	callsBefore := conn.applyCalls
	j3, _ := EnqueueHygieneApply(env.store, "records", cur2, cur2.Revision, false)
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
	_, job, err := ApproveAndEnqueueHygieneApply(env.hyg, env.store, "records", opp, opp.Revision)
	if err != nil {
		t.Fatal(err)
	}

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
	jobDry1, err := EnqueueHygieneApply(env.store, "records", opp1, opp1.Revision, true)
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
	jobDry2, _ := EnqueueHygieneApply(env.store, "records", opp2, opp2.Revision, true)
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
	jDryApp, _ := EnqueueHygieneApply(env.store, "records", curDry2, curDry2.Revision, true)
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
	jApp, _ := EnqueueHygieneApply(env.store, "records", cA, cA.Revision, false)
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

	// Canceling an in-flight apply job: store.Cancel + CancelJob stops the runner
	// while the runner keeps status=applying; durable cancel handler restores pending.
	opps := env.hyg.ListOpportunities(hygiene.OpportunityFilter{Service: "svc-write"})
	if len(opps) != 1 {
		t.Fatalf("opps = %+v", opps)
	}
	claimed, jApp, err := ApproveAndEnqueueHygieneApply(env.hyg, env.store, "records", opps[0], opps[0].Revision)
	if err != nil {
		t.Fatal(err)
	}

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
	// Simulate explicit durable cancel handler restoring pending.
	_, _ = env.hyg.RestoreOpportunityPending(claimed.ID)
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
	if _, err := EnqueueHygieneApply(nil, "records", shared.CleanupOpportunity{ID: "x", Service: "s", Revision: "r"}, "r", false); !errors.Is(err, ErrSyncQueueDisabled) {
		t.Fatalf("nil queue apply = %v", err)
	}
	if _, err := EnqueueHygieneApply(env.store, "records", shared.CleanupOpportunity{ID: "x", Service: "s"}, "", false); !errors.Is(err, hygiene.ErrRevisionRequired) {
		t.Fatalf("missing revision apply = %v", err)
	}
	if got := ParseHygieneApplyPayload(json.RawMessage(`{"opportunity_id":" opp1 ","revision":" rev1 ","dry_run":true}`)); got.OpportunityID != "opp1" || got.Revision != "rev1" || !got.DryRun {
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

// Finding 1 regression: generic JobStore.Enqueue must refuse hygiene_apply and
// create no job, and the runner must refuse any apply job lacking an approved
// reviewed revision.
func TestHygieneApply_GenericEnqueueRejectedAndUnapprovedBlocked(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	opp, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-bypass-1", Summary: "Pending item",
		Items: []shared.HygieneItemRef{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
	})

	// Direct generic JobStore.Enqueue of hygiene_apply must fail and create no job.
	_, err := env.store.Enqueue(SyncEnqueue{
		Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
		EntityKey: "opp:" + opp.ID,
		Payload:   map[string]any{"opportunity_id": opp.ID, "revision": opp.Revision},
	})
	if !errors.Is(err, ErrSyncApprovalRequired) {
		t.Fatalf("generic Enqueue hygiene_apply err = %v, want ErrSyncApprovalRequired", err)
	}
	if got := len(env.store.List(SyncFilter{})); got != 0 {
		t.Fatalf("generic Enqueue created %d jobs, want 0", got)
	}

	// Runner directly invoked with empty revision or pending opportunity must fail terminally with zero upstream calls.
	for _, raw := range []string{
		`{"opportunity_id":"` + opp.ID + `"}`,
		`{"opportunity_id":"` + opp.ID + `","revision":"` + opp.Revision + `"}`,
	} {
		_, rerr := (&hygieneApplyRunner{run: env.run}).Run(context.Background(), SyncJob{
			ID: "j-bad", Kind: "records", JobType: SyncJobTypeHygieneApply, Service: "svc-write",
			Payload: json.RawMessage(raw),
		})
		if !errors.Is(rerr, ErrSyncTerminal) {
			t.Fatalf("runner unapproved apply (%s) err = %v, want ErrSyncTerminal", raw, rerr)
		}
	}
	if conn.applyCalls != 0 {
		t.Fatalf("unapproved apply called connector %d times, want 0", conn.applyCalls)
	}
	if cur, _ := env.hyg.GetOpportunity(opp.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("unapproved apply mutated opp status: %+v", cur)
	}
}

// Finding 3 regression: worker shutdown -> rescan with changed survivor -> restart.
// Opportunity stays applying across shutdown and rescan, and restarted worker
// never executes a changed action (and refuses to run if stored revision drifted).
func TestHygieneApply_ShutdownRescanChangedSurvivorRestart(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	if _, err := env.hyg.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc-write", CheckID: "dup-items", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	applyStarted := make(chan struct{})
	var once sync.Once
	allowApplyComplete := make(chan struct{})
	var appliedKeepers []string
	var mu sync.Mutex

	detectKeeper := "A"
	conn := env.addSimpleConnector("svc-write", shared.HygieneCheckSpec{
		ID: "dup-items", Kind: "records", Label: "Dup", CanApply: true,
	})
	conn.detectFn = func(_ context.Context, _ string, _ map[string]any) ([]shared.CleanupOpportunity, error) {
		keeper := detectKeeper
		other := "B"
		if keeper == "B" {
			other = "A"
		}
		return []shared.CleanupOpportunity{{
			Fingerprint:   "fp-survivor",
			Summary:       "Merge " + other + " into " + keeper,
			ActionLabel:   "Merge " + other + " into " + keeper,
			ActionPayload: map[string]any{"keeper_id": keeper, "merge_ids": []string{other}},
		}}, nil
	}
	conn.applyFn = func(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		keeper, _ := opp.ActionPayload["keeper_id"].(string)
		interrupted := false
		once.Do(func() {
			close(applyStarted)
			<-ctx.Done()
			interrupted = true
		})
		if interrupted {
			return shared.HygieneApplyResult{}, ctx.Err()
		}
		<-allowApplyComplete
		mu.Lock()
		appliedKeepers = append(appliedKeepers, keeper)
		mu.Unlock()
		return shared.HygieneApplyResult{Applied: true, Message: "merged " + keeper}, nil
	}

	// Step 1: initial scan detects survivor A (rev R1).
	_, _ = EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	env.worker.RunOnce(context.Background(), "w0")

	opps := env.hyg.ListOpportunities(hygiene.OpportunityFilter{Service: "svc-write", CheckID: "dup-items"})
	if len(opps) != 1 || opps[0].ActionPayload["keeper_id"] != "A" {
		t.Fatalf("initial opps = %+v", opps)
	}
	oppRev1 := opps[0]

	// Step 2: admin approves opp1 (keeper A, rev R1).
	_, applyJob, err := ApproveAndEnqueueHygieneApply(env.hyg, env.store, "records", oppRev1, oppRev1.Revision)
	if err != nil {
		t.Fatal(err)
	}

	// Step 3: start worker pool and stop it mid-apply (graceful shutdown).
	w1 := NewSyncWorker(env.store, env.reg, SyncWorkerOptions{Workers: 1, Poll: 5 * time.Millisecond})
	w1.now = func() time.Time { return env.now }
	w1.Start()
	<-applyStarted
	w1.Stop()

	// After shutdown: opp1 MUST still be applying with rev R1, and job back in queued with 0 attempts.
	curAfterStop, _ := env.hyg.GetOpportunity(oppRev1.ID)
	appRevAfterStop, _, _ := env.hyg.GetOpportunityApproval(oppRev1.ID)
	jobAfterStop, _ := env.store.GetByID(applyJob.ID)
	if curAfterStop.Status != shared.HygieneStatusApplying || appRevAfterStop != oppRev1.Revision {
		t.Fatalf("after Stop: opp=%+v approvedRev=%q (want applying/%q)", curAfterStop, appRevAfterStop, oppRev1.Revision)
	}
	if jobAfterStop.State != SyncJobQueued || jobAfterStop.Attempts != 0 {
		t.Fatalf("after Stop: job=%+v (want queued/0 attempts)", jobAfterStop)
	}

	// Step 4: rescan runs with CHANGED survivor B!
	detectKeeper = "B"
	env.now = env.now.Add(time.Minute)
	jScan2, _ := EnqueueHygieneCheck(env.store, "records", "svc-write", "dup-items")
	runnerScan, _ := env.reg.For("records", SyncJobTypeHygieneCheck)
	scanJob, _ := env.store.GetByID(jScan2.ID)
	if _, err := runnerScan.Run(context.Background(), scanJob); err != nil {
		t.Fatal(err)
	}
	_, _ = env.store.Cancel(jScan2.ID)
	curAfterRescan, _ := env.hyg.GetOpportunity(oppRev1.ID)
	if curAfterRescan.Status != shared.HygieneStatusApplying || curAfterRescan.Revision != oppRev1.Revision || curAfterRescan.ActionPayload["keeper_id"] != "A" {
		t.Fatalf("rescan modified applying opp1: %+v", curAfterRescan)
	}

	// Step 5: restart worker -> executes ONLY the reviewed proposal (keeper A), NEVER keeper B!
	close(allowApplyComplete)
	w2 := NewSyncWorker(env.store, env.reg, SyncWorkerOptions{Workers: 1, Poll: 5 * time.Millisecond})
	w2.now = func() time.Time { return env.now }
	if !w2.RunOnce(context.Background(), "w2") {
		t.Fatal("restarted worker must run queued apply job")
	}
	w2.Stop()

	finalJob, _ := env.store.GetByID(applyJob.ID)
	finalOpp, _ := env.hyg.GetOpportunity(oppRev1.ID)
	if finalJob.State != SyncJobSucceeded || finalOpp.Status != shared.HygieneStatusApplied {
		t.Fatalf("after restart: job=%s opp=%+v", finalJob.State, finalOpp)
	}
	if len(appliedKeepers) != 1 || appliedKeepers[0] != "A" {
		t.Fatalf("appliedKeepers = %v, want [A] (reviewed proposal only)", appliedKeepers)
	}

	// Step 6 (defense in depth): if an applying opportunity's stored revision diverges
	// from the job's approved_revision before execution, runner refuses to run ANY action!
	oppDrift, _ := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-write", Kind: "records", CheckID: "dup-items",
		Fingerprint: "fp-drift", Summary: "Original A",
		ActionLabel:   "Merge B into A",
		ActionPayload: map[string]any{"keeper_id": "A"},
	})
	claimedDrift, jobDrift, err := ApproveAndEnqueueHygieneApply(env.hyg, env.store, "records", oppDrift, oppDrift.Revision)
	if err != nil {
		t.Fatal(err)
	}
	// Tamper stored content/revision in SQLite while keeping status=applying and approved_revision=old.
	tampered := oppDrift
	tampered.ActionPayload = map[string]any{"keeper_id": "B"}
	tampered.Revision = shared.HygieneOpportunityRevision(tampered)
	tb, _ := json.Marshal(tampered.ActionPayload)
	_, _ = env.hyg.DB().Exec(`UPDATE cleanup_opportunities SET action_payload_json=?, revision=? WHERE id=?`,
		string(tb), tampered.Revision, claimedDrift.ID)

	env.now = env.now.Add(time.Minute)
	w2b := NewSyncWorker(env.store, env.reg, SyncWorkerOptions{Workers: 1})
	w2b.now = func() time.Time { return env.now }
	w2b.RunOnce(context.Background(), "w3")
	gotDriftJob, _ := env.store.GetByID(jobDrift.ID)
	if gotDriftJob.State != SyncJobFailed || gotDriftJob.LastErrorClass != SyncErrorClassTerminal {
		t.Fatalf("drifted revision job = %+v, want terminal failure", gotDriftJob)
	}
	if len(appliedKeepers) != 1 || appliedKeepers[0] != "A" {
		t.Fatalf("drifted proposal must NOT be executed! appliedKeepers=%v", appliedKeepers)
	}
}

// Finding 4 regression: atomic shared-DB approval+enqueue rollback on failure,
// and durable recovery of orphaned applying claims across reopen for BOTH
// shared-DB and separate-DB layouts.
func TestHygieneApproveAndEnqueue_AtomicTxAndReopenRecovery(t *testing.T) {
	t.Run("shared-db-atomic-rollback-and-reopen-recovery", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "shared.db")
		hygStore, err := hygiene.OpenStore(nil, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		jobStore, err := OpenJobStore(hygStore.DB(), dbPath)
		if err != nil {
			t.Fatal(err)
		}

		opp, _ := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
			Service: "svc-write", Kind: "records", CheckID: "dup-items",
			Fingerprint: "fp-shared", Summary: "Shared tx opp",
		})

		// Force job insert to fail inside the transaction by renaming sync_jobs table.
		if _, err := hygStore.DB().Exec(`ALTER TABLE sync_jobs RENAME TO sync_jobs_broken`); err != nil {
			t.Fatal(err)
		}
		_, _, err = ApproveAndEnqueueHygieneApply(hygStore, jobStore, "records", opp, opp.Revision)
		if err == nil {
			t.Fatal("expected error when sync_jobs insert fails inside transaction")
		}
		// Opportunity MUST have rolled back cleanly to pending (NOT stranded in applying)!
		afterRollback, _ := hygStore.GetOpportunity(opp.ID)
		if afterRollback.Status != shared.HygieneStatusPending {
			t.Fatalf("rollback failed: opp status = %s, want pending", afterRollback.Status)
		}

		// Restore sync_jobs table and simulate a pre-existing interrupted approval row on shared DB.
		if _, err := hygStore.DB().Exec(`ALTER TABLE sync_jobs_broken RENAME TO sync_jobs`); err != nil {
			t.Fatal(err)
		}
		if _, err := hygStore.ClaimOpportunityApplying(opp.ID, opp.Revision); err != nil {
			t.Fatal(err)
		}
		_ = jobStore.Close()
		_ = hygStore.Close()

		// Reopen stores and run ReconcileOrphanedApplying -> restores orphaned applying row to pending.
		hyg2, err := hygiene.OpenStore(nil, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer hyg2.Close()
		job2, err := OpenJobStore(hyg2.DB(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer job2.Close()

		recovered, err := ReconcileOrphanedApplying(hyg2, job2)
		if err != nil || recovered != 1 {
			t.Fatalf("shared-db ReconcileOrphanedApplying = (%d,%v), want (1,nil)", recovered, err)
		}
		cur, _ := hyg2.GetOpportunity(opp.ID)
		if cur.Status != shared.HygieneStatusPending {
			t.Fatalf("after shared-db reopen recovery: status = %s, want pending", cur.Status)
		}
	})

	t.Run("separate-db-interrupted-approval-reopen-recovery", func(t *testing.T) {
		dir := t.TempDir()
		hygPath := filepath.Join(dir, "hygiene.db")
		jobPath := filepath.Join(dir, "sync_jobs.db")
		hygStore, err := hygiene.OpenStore(nil, hygPath)
		if err != nil {
			t.Fatal(err)
		}
		jobStore, err := OpenJobStore(nil, jobPath)
		if err != nil {
			t.Fatal(err)
		}

		opp, _ := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
			Service: "svc-write", Kind: "records", CheckID: "dup-items",
			Fingerprint: "fp-sep", Summary: "Separate db opp",
		})
		// Simulate crash between ClaimOpportunityApplying and EnqueueHygieneApply on separate DBs.
		if _, err := hygStore.ClaimOpportunityApplying(opp.ID, opp.Revision); err != nil {
			t.Fatal(err)
		}
		_ = jobStore.Close()
		_ = hygStore.Close()

		// Reopen both separate DBs and run ReconcileOrphanedApplying.
		hyg2, err := hygiene.OpenStore(nil, hygPath)
		if err != nil {
			t.Fatal(err)
		}
		defer hyg2.Close()
		job2, err := OpenJobStore(nil, jobPath)
		if err != nil {
			t.Fatal(err)
		}
		defer job2.Close()

		recovered, err := ReconcileOrphanedApplying(hyg2, job2)
		if err != nil || recovered != 1 {
			t.Fatalf("separate-db ReconcileOrphanedApplying = (%d,%v), want (1,nil)", recovered, err)
		}
		cur, _ := hyg2.GetOpportunity(opp.ID)
		if cur.Status != shared.HygieneStatusPending {
			t.Fatalf("after separate-db reopen recovery: status = %s, want pending", cur.Status)
		}
	})
}

// Finding 5 regression: dry-run failures must redact secrets from persisted job
// errors and worker logs while preserving retry classification and Retry-After.
func TestHygieneApplyRunner_DryRunErrorRedaction(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "dry_redact.db")
	jobStore, err := OpenJobStore(nil, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jobStore.Close() })
	hygStore, err := hygiene.OpenStore(jobStore.DB(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hygStore.Close() })

	h := newFixtureHost("https://aegis.example.com")
	h.services["svc-dry"] = fixtureService{Name: "Svc Dry", Action: "inject"}
	dryConn := &stubHygieneDryConnector{
		stubHygieneConnector: stubHygieneConnector{
			specs: []shared.HygieneCheckSpec{{ID: "dry-check", Service: "svc-dry", Kind: "records", Label: "Dry", CanApply: true}},
		},
	}
	h.connectors["svc-dry"] = dryConn

	run := &Runners{Host: h, Connectors: h.connectors, Jobs: jobStore, Hygiene: hygStore}
	reg := NewRunnerRegistry()
	run.Register(reg)
	base := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	jobStore.now = func() time.Time { return base }
	worker := NewSyncWorker(jobStore, reg, SyncWorkerOptions{Workers: 1, Logger: logger})
	worker.now = func() time.Time { return base }

	opp, _ := hygStore.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc-dry", Kind: "records", CheckID: "dry-check",
		Fingerprint: "fp-dry-redact", Summary: "Dry redact test",
	})

	// 1. Retryable dry-run error with synthetic secret -> redacted in DB + logs, honors 35s Retry-After.
	dryConn.dryRunFn = func(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{}, &shared.HygieneRetryAfter{
			Err:   errors.New("429 dry failed for alice@example.com Bearer drysecret999 token=sk-supersecret99"),
			After: 35 * time.Second,
		}
	}
	j1, err := EnqueueHygieneApply(jobStore, "records", opp, opp.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if !worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected retryable dry-run job to run")
	}
	got1, _ := jobStore.GetByID(j1.ID)
	if got1.State != SyncJobQueued || got1.LastErrorClass != SyncErrorClassRetry || got1.NextRunAt.Sub(base) != 35*time.Second {
		t.Fatalf("retryable dry-run job = %s/%s delta=%v", got1.State, got1.LastErrorClass, got1.NextRunAt.Sub(base))
	}
	for _, secret := range []string{"alice@example.com", "drysecret999", "sk-supersecret99"} {
		if strings.Contains(got1.LastError, secret) {
			t.Fatalf("persisted job last_error leaked %q: %q", secret, got1.LastError)
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("worker logs leaked %q: %q", secret, logBuf.String())
		}
	}
	if cur, _ := hygStore.GetOpportunity(opp.ID); cur.Status != shared.HygieneStatusPending {
		t.Fatalf("dry-run error mutated opp status: %+v", cur)
	}

	// 2. Terminal dry-run error with synthetic secret -> redacted in DB + logs, fails terminally on attempt 1.
	_, _ = jobStore.Cancel(j1.ID)
	dryConn.dryRunFn = func(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: Bearer ya29.termsecret999 for bob@example.com", kinds.ErrUnauthorized)
	}
	j2, err := EnqueueHygieneApply(jobStore, "records", opp, opp.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if !worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected terminal dry-run job to run")
	}
	got2, _ := jobStore.GetByID(j2.ID)
	if got2.State != SyncJobFailed || got2.LastErrorClass != SyncErrorClassTerminal || got2.Attempts != 1 {
		t.Fatalf("terminal dry-run job = %+v", got2)
	}
	for _, secret := range []string{"ya29.termsecret999", "bob@example.com"} {
		if strings.Contains(got2.LastError, secret) {
			t.Fatalf("terminal dry-run job last_error leaked %q: %q", secret, got2.LastError)
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("worker logs leaked terminal dry-run secret %q: %q", secret, logBuf.String())
		}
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

func TestHygieneApplyRunner_CanonicalNameOverrideRealAndDryRun(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	conn := &stubHygieneDryConnector{
		stubHygieneConnector: stubHygieneConnector{
			specs: []shared.HygieneCheckSpec{
				{ID: "dup-items", Kind: "records", Label: "Duplicate items", CanApply: true},
			},
		},
	}
	var sawDryCanonical string
	conn.dryRunFn = func(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
		sawDryCanonical = shared.HygieneCanonicalDisplayName(ctx)
		return shared.HygieneApplyResult{Applied: false, Done: true, Message: "dry checked"}, nil
	}
	env.addConnector("svc-write", conn)

	opp, err := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service:       "svc-write",
		Kind:          "records",
		CheckID:       "dup-items",
		Fingerprint:   "fp-cname-1",
		Summary:       "Merge duplicates",
		ActionPayload: map[string]any{"keeper_id": "k1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run with canonical_name passes override in memory without mutating stored opp.
	dryJob, err := EnqueueHygieneApplyWithCanonicalName(env.store, "records", opp, opp.Revision, true, "Clean Dry Name")
	if err != nil {
		t.Fatal(err)
	}
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected dry-run job to run")
	}
	if sawDryCanonical != "Clean Dry Name" {
		t.Fatalf("dry-run canonical name = %q, want Clean Dry Name", sawDryCanonical)
	}
	afterDry, _ := env.hyg.GetOpportunity(opp.ID)
	if afterDry.Revision != opp.Revision || afterDry.ActionPayload[shared.HygieneCanonicalDisplayNameKey] != nil {
		t.Fatalf("dry-run must not mutate stored opp: %+v", afterDry)
	}
	_ = dryJob

	// 2. Real approve with updatedPayload passes override into ApplyHygiene and updates approved revision.
	updated := shared.CloneHygieneMap(opp.ActionPayload)
	updated[shared.HygieneCanonicalDisplayNameKey] = "Clean Real Name"
	_, _, err = ApproveAndEnqueueHygieneApplyWithPayload(env.hyg, env.store, "records", opp, opp.Revision, updated)
	if err != nil {
		t.Fatal(err)
	}
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected real apply job to run")
	}
	if len(conn.lastApplied.ActionPayload) == 0 || conn.lastApplied.ActionPayload[shared.HygieneCanonicalDisplayNameKey] != "Clean Real Name" {
		t.Fatalf("lastApplied payload = %+v", conn.lastApplied.ActionPayload)
	}
}

func TestHygieneApplyRunner_EarlyTerminalErrorsPreserveOperationMetadata(t *testing.T) {
	env := newHygieneTestEnv(t, nil)
	env.host.connectors["svc-write"] = &stubHygieneConnector{
		specs: []shared.HygieneCheckSpec{{
			ID:       "dup-items",
			Service:  "svc-write",
			Kind:     "records",
			Label:    "Duplicate items",
			CanApply: false,
		}},
	}

	opp, err := env.hyg.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc-write",
		Kind:        "records",
		CheckID:     "dup-items",
		Fingerprint: "fp-readonly-meta",
		Summary:     "Duplicate group",
		ActionLabel: "Remove duplicate",
		Items:       []shared.HygieneItemRef{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
		ActionPayload: map[string]any{
			"keeper_id": "a",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Insert an unapproved hygiene_apply job row directly in SQLite (bypassing
	// Enqueue's approval guard) to verify the worker's early terminal error path
	// still populates service, check_id, kind, and dry_run on the recorded op.
	job, err := env.store.Enqueue(SyncEnqueue{
		Kind:      "records",
		JobType:   SyncJobTypeHygieneApply,
		Service:   "svc-write",
		EntityKey: "opp:" + opp.ID,
		Trigger:   shared.SyncTriggerSystem,
		Payload:   map[string]any{"opportunity_id": opp.ID, "revision": opp.Revision, "dry_run": true},
		approved:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Reset job to queued with dry_run=true while opp remains pending (unapproved).
	if _, err := env.store.db.Exec(`UPDATE sync_jobs SET state='queued', payload='{"opportunity_id":"`+opp.ID+`","revision":"`+opp.Revision+`","dry_run":true}' WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(time.Minute)
	if !env.worker.RunOnce(context.Background(), "w1") {
		t.Fatal("expected job to run")
	}
	failedJob, err := env.store.GetByID(job.ID)
	if err != nil || failedJob.State != SyncJobFailed {
		t.Fatalf("expected failed job, got %+v (err=%v)", failedJob, err)
	}
	ops, err := env.store.ListOperations(SyncOperationFilter{JobTypes: []string{SyncJobTypeHygieneApply}})
	if err != nil {
		t.Fatal(err)
	}
	if ops.Total != 1 {
		t.Fatalf("expected 1 recorded op, got %+v", ops)
	}
	got := ops.Operations[0]
	if got.Service != "svc-write" || got.CheckID != "dup-items" || got.Kind != "records" || !got.DryRun {
		t.Fatalf("early terminal error dropped operation metadata: %+v", got)
	}
}
