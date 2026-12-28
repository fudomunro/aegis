package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func strP(s string) *string { return &s }

// ynabMockServer is a thread-safe httptest mock for YNAB plan/budget, payee,
// transaction, DELETE merge, and PATCH rename endpoints.
type ynabMockServer struct {
	mu                   sync.Mutex
	server               *httptest.Server
	plans                []map[string]any
	payeesByPlan         map[string][]YnabPayee
	txsByPlan            map[string][]YnabTransaction
	useBudgetsOnly       bool // return 404 for /plans/* so fallback to /budgets/* is exercised
	cursorPagePayees     bool // paginate payees via next_cursor
	numberPagePayees     bool // paginate payees via next_page
	writeStatusOverride  int  // if non-zero, DELETE/PATCH return this status (e.g. 403 read-only token)
	writeBodyOverride    string
	deleteStatusByID     map[string]int // optional per-payee DELETE status override (e.g. 404 or 429)
	deleteRetryAfter     string
	deleteFailOnCall     int // if > 0, the Nth DELETE call returns 429 with deleteRetryAfter
	deleteCallCount      int
	patchFailOnce429     bool
	patchRetryAfter      string
	deletedCalls         []string // recorded "DELETE path?query"
	patchedCalls         []string // recorded "PATCH path -> newName"
	getPayeesCalls       int
	listTxErrStatus      int
}

func newYNABMockServer(t *testing.T, basePath string) *ynabMockServer {
	t.Helper()
	m := &ynabMockServer{
		payeesByPlan:    map[string][]YnabPayee{},
		txsByPlan:       map[string][]YnabTransaction{},
		deleteStatusByID: map[string]int{},
	}
	mux := http.NewServeMux()
	route := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(basePath+pattern, h)
	}

	handlePlans := func(w http.ResponseWriter, r *http.Request, field string) {
		m.mu.Lock()
		plans := append([]map[string]any(nil), m.plans...)
		budgetsOnly := m.useBudgetsOnly
		m.mu.Unlock()
		if field == "plans" && budgetsOnly {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{field: plans},
		})
	}
	route("/plans", func(w http.ResponseWriter, r *http.Request) { handlePlans(w, r, "plans") })
	route("/budgets", func(w http.ResponseWriter, r *http.Request) { handlePlans(w, r, "budgets") })
	route("/budgets/{id}/accounts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"accounts": []any{}}})
	})

	handlePayees := func(w http.ResponseWriter, r *http.Request, prefix, planID string) {
		m.mu.Lock()
		m.getPayeesCalls++
		if prefix == "plans" && m.useBudgetsOnly {
			m.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		payees := append([]YnabPayee(nil), m.payeesByPlan[planID]...)
		cursorMode := m.cursorPagePayees
		numberMode := m.numberPagePayees
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if cursorMode && len(payees) > 1 {
			cur := r.URL.Query().Get("cursor")
			if cur == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"payees":      payees[:1],
						"next_cursor": "page-2",
					},
				})
				return
			}
			if cur == "page-2" {
				// Include duplicate of first item to verify deduplication across pages.
				page2 := append([]YnabPayee{payees[0]}, payees[1:]...)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"payees": page2,
					},
				})
				return
			}
		}
		if numberMode && len(payees) > 1 {
			p := r.URL.Query().Get("page")
			if p == "" || p == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"payees":    payees[:1],
						"next_page": 2,
					},
				})
				return
			}
			if p == "2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"payees": payees[1:],
					},
				})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"payees": payees,
			},
		})
	}

	handleTransactions := func(w http.ResponseWriter, r *http.Request, prefix, planID string) {
		m.mu.Lock()
		if prefix == "plans" && m.useBudgetsOnly {
			m.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if m.listTxErrStatus != 0 {
			code := m.listTxErrStatus
			m.mu.Unlock()
			w.WriteHeader(code)
			return
		}
		txs := append([]YnabTransaction(nil), m.txsByPlan[planID]...)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"transactions": txs,
			},
		})
	}

	routePrefix := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(strings.TrimPrefix(r.URL.Path, basePath+"/"+prefix+"/"), "/")
			parts := strings.Split(rel, "/")
			if len(parts) == 2 && parts[1] == "payees" && r.Method == http.MethodGet {
				handlePayees(w, r, prefix, parts[0])
				return
			}
			if len(parts) == 2 && parts[1] == "transactions" && r.Method == http.MethodGet {
				handleTransactions(w, r, prefix, parts[0])
				return
			}
			if len(parts) == 3 && parts[1] == "payees" && r.Method == http.MethodDelete {
				planID, payeeID := parts[0], parts[2]
				m.mu.Lock()
				if prefix == "plans" && m.useBudgetsOnly {
					m.mu.Unlock()
					http.NotFound(w, r)
					return
				}
				m.deleteCallCount++
				m.deletedCalls = append(m.deletedCalls, r.Method+" "+r.URL.RequestURI())
				if m.writeStatusOverride != 0 {
					code, body := m.writeStatusOverride, m.writeBodyOverride
					m.mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(code)
					if body != "" {
						_, _ = w.Write([]byte(body))
					}
					return
				}
				if m.deleteFailOnCall > 0 && m.deleteCallCount == m.deleteFailOnCall {
					ra := m.deleteRetryAfter
					m.mu.Unlock()
					if ra != "" {
						w.Header().Set("Retry-After", ra)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				if code, ok := m.deleteStatusByID[payeeID]; ok {
					ra := m.deleteRetryAfter
					m.mu.Unlock()
					if code == http.StatusTooManyRequests && ra != "" {
						w.Header().Set("Retry-After", ra)
					}
					w.WriteHeader(code)
					return
				}
				// Mark deleted in mock state.
				list := m.payeesByPlan[planID]
				for i := range list {
					if list[i].ID == payeeID {
						list[i].Deleted = true
					}
				}
				m.payeesByPlan[planID] = list
				m.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"payee": map[string]any{"id": payeeID, "deleted": true}},
				})
				return
			}
			if len(parts) == 3 && parts[1] == "payees" && r.Method == http.MethodPatch {
				planID, payeeID := parts[0], parts[2]
				m.mu.Lock()
				if prefix == "plans" && m.useBudgetsOnly {
					m.mu.Unlock()
					http.NotFound(w, r)
					return
				}
				if m.writeStatusOverride != 0 {
					code, body := m.writeStatusOverride, m.writeBodyOverride
					m.mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(code)
					if body != "" {
						_, _ = w.Write([]byte(body))
					}
					return
				}
				if m.patchFailOnce429 {
					m.patchFailOnce429 = false
					ra := m.patchRetryAfter
					m.mu.Unlock()
					if ra != "" {
						w.Header().Set("Retry-After", ra)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				var body struct {
					Payee struct {
						Name string `json:"name"`
					} `json:"payee"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				newName := body.Payee.Name
				m.patchedCalls = append(m.patchedCalls, r.Method+" "+r.URL.Path+" -> "+newName)
				list := m.payeesByPlan[planID]
				for i := range list {
					if list[i].ID == payeeID {
						list[i].Name = newName
					}
				}
				m.payeesByPlan[planID] = list
				m.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"payee": map[string]any{"id": payeeID, "name": newName}},
				})
				return
			}
			http.NotFound(w, r)
		}
	}
	route("/plans/", routePrefix("plans"))
	route("/budgets/", routePrefix("budgets"))

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *ynabMockServer) connector(t *testing.T, token string) (*YNABConnector, *testHost) {
	t.Helper()
	h := newTestHost("https://aegis.example.com")
	h.setService(YNABServiceID, m.server.URL+"/v1")
	if token != "" {
		h.services[YNABServiceID].Headers = map[string]string{"Authorization": "Bearer " + token}
	}
	return NewYNABConnector(h), h
}

func txWithPayee(id, payeeID, payeeName string) YnabTransaction {
	return YnabTransaction{
		ID:        id,
		Date:      "2026-01-10",
		Amount:    -12500,
		PayeeID:   strP(payeeID),
		PayeeName: strP(payeeName),
		AccountID: "a1",
	}
}

func TestYNABNeutralTransaction_PayeeAndCategoryIDEnrichment(t *testing.T) {
	c := &YNABConnector{}
	tx := c.NeutralTransactionCurrency("plan-1", []YNABAccount{{ID: "a1", Name: "Checking", Type: "checking"}}, YnabTransaction{
		ID:          "t1",
		Date:        "2026-02-01",
		Amount:      -15990,
		PayeeID:     strP("payee-123"),
		PayeeName:   strP("Blue Bottle Coffee"),
		CategoryID:  strP("cat-456"),
		CategoryName: strP("Dining"),
		AccountID:   "a1",
		Cleared:     "cleared",
	}, "USD")

	if tx.Extra["payee_id"] != "payee-123" || tx.Extra["category_id"] != "cat-456" {
		t.Fatalf("tx.Extra = %+v", tx.Extra)
	}
	if len(tx.Sources) != 1 || tx.Sources[0].Extra["payee_id"] != "payee-123" || tx.Sources[0].Extra["category_id"] != "cat-456" {
		t.Fatalf("tx.Sources[0].Extra = %+v", tx.Sources)
	}
	// Mutating tx.Extra must not mutate Sources[0].Extra.
	tx.Extra["payee_id"] = "mutated"
	if tx.Sources[0].Extra["payee_id"] != "payee-123" {
		t.Fatal("Sources[0].Extra must not alias tx.Extra")
	}

	// Nil / blank payee_id and category_id are omitted cleanly.
	bare := c.NeutralTransactionCurrency("plan-1", nil, YnabTransaction{
		ID:         "t2",
		Date:       "2026-02-02",
		Amount:     -500,
		PayeeID:    strP("  "),
		CategoryID: nil,
		Cleared:    "cleared",
	}, "USD")
	if _, hasPayee := bare.Extra["payee_id"]; hasPayee {
		t.Fatalf("blank payee_id should be omitted: %+v", bare.Extra)
	}
	if _, hasCat := bare.Extra["category_id"]; hasCat {
		t.Fatalf("nil category_id should be omitted: %+v", bare.Extra)
	}
}

func TestYNABListPayees_PaginationAndPathFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Cursor pagination over /plans/{id}/payees with duplicate dedupe across pages.
	m1 := newYNABMockServer(t, "/v1")
	m1.plans = []map[string]any{
		{"id": "p1", "name": "Personal"},
		{"id": "p-del", "name": "Deleted Plan", "deleted": true},
	}
	m1.cursorPagePayees = true
	m1.payeesByPlan["p1"] = []YnabPayee{
		{ID: "y1", Name: "Blue Bottle"},
		{ID: "y2", Name: "SQ *BLUE BOTTLE", TransferAccountID: nil},
	}
	c1, _ := m1.connector(t, "pat-1")

	payees, err := c1.ListPayees(ctx, "p1")
	if err != nil {
		t.Fatalf("ListPayees cursor pagination: %v", err)
	}
	if len(payees) != 2 || payees[0].ID != "y1" || payees[1].ID != "y2" {
		t.Fatalf("payees = %+v, want 2 deduped payees across cursor pages", payees)
	}

	planPayees, err := c1.ListUserPayees(ctx)
	if err != nil {
		t.Fatalf("ListUserPayees: %v", err)
	}
	if len(planPayees) != 1 || planPayees[0].PlanID != "p1" || len(planPayees[0].Payees) != 2 {
		t.Fatalf("ListUserPayees = %+v", planPayees)
	}

	// 2. Numeric page pagination and fallback from /plans/* to /budgets/*.
	m2 := newYNABMockServer(t, "/v1")
	m2.useBudgetsOnly = true
	m2.numberPagePayees = true
	m2.plans = []map[string]any{{"id": "b1", "name": "Legacy Budget"}}
	m2.payeesByPlan["b1"] = []YnabPayee{
		{ID: "y1", Name: "Target"},
		{ID: "y2", Name: "Target #104"},
	}
	c2, _ := m2.connector(t, "pat-2")

	payees2, err := c2.ListPayees(ctx, "b1")
	if err != nil {
		t.Fatalf("ListPayees budgets fallback + page pagination: %v", err)
	}
	if len(payees2) != 2 || payees2[0].Name != "Target" || payees2[1].Name != "Target #104" {
		t.Fatalf("payees2 = %+v", payees2)
	}

	// 3. Empty planID and missing token errors.
	if _, err := c2.ListPayees(ctx, "  "); err == nil {
		t.Fatal("empty planID must fail")
	}
	cNoTok := NewYNABConnector(newTestHost("https://aegis.example.com"))
	if _, err := cNoTok.ListPayees(ctx, "p1"); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("missing token ListPayees err = %v, want ErrUnauthorized", err)
	}
	if _, err := cNoTok.ListUserPayees(ctx); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("missing token ListUserPayees err = %v, want ErrUnauthorized", err)
	}
}

func TestYNABHygiene_SpecDeclaration(t *testing.T) {
	c := NewYNABConnector(newTestHost("https://aegis.example.com"))
	specs := c.HygieneChecks()
	if err := ValidateHygieneProviderSpecs(YNABServiceID, specs); err != nil {
		t.Fatalf("ValidateHygieneProviderSpecs: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("specs = %+v", specs)
	}
	spec := specs[0]
	if spec.ID != YNABDuplicatePayeesCheckID || spec.Service != YNABServiceID || spec.Kind != "transactions" || !spec.CanApply {
		t.Fatalf("spec = %+v", spec)
	}

	// Verify declared rule fields and defaults pass shared.ValidateHygieneCheckSpec and ValidateHygieneRules.
	if err := shared.ValidateHygieneCheckSpec(spec); err != nil {
		t.Fatalf("ValidateHygieneCheckSpec: %v", err)
	}
	defaults := shared.DefaultHygieneRules(spec)
	if defaults["strip_bank_prefixes"] != true || defaults["min_similarity"] != 85 || defaults["min_transactions"] != 1 {
		t.Fatalf("defaults = %+v", defaults)
	}
	if _, ok := defaults["ignore_payees"].([]string); !ok {
		t.Fatalf("ignore_payees default = %#v, want []string", defaults["ignore_payees"])
	}
	if _, err := shared.ValidateHygieneRules(spec, nil); err != nil {
		t.Fatalf("ValidateHygieneRules(defaults): %v", err)
	}

	// Discoverable via CollectHygieneChecks and FindHygieneCheck.
	reg := map[string]ServiceConnector{YNABServiceID: c}
	found, hp, ok := FindHygieneCheck(reg, YNABServiceID, YNABDuplicatePayeesCheckID)
	if !ok || hp == nil || found.ID != YNABDuplicatePayeesCheckID {
		t.Fatalf("FindHygieneCheck = (%+v, %v, %v)", found, hp, ok)
	}
}

func TestYNABHygiene_DetectHygiene_ClusteringCanonicalSelectionAndLinks(t *testing.T) {
	ctx := context.Background()
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{
		{"id": "plan-main", "name": "Household"},
	}
	m.payeesByPlan["plan-main"] = []YnabPayee{
		// Group 1: Blue Coffee — tie in transaction count (2 vs 2), clean mixed-case name wins over ALL CAPS with bank prefix.
		{ID: "p-bb-1", Name: "Blue Bottle Coffee", Deleted: false},
		{ID: "p-bb-2", Name: "SQ *BLUE BOTTLE COFFEE", Deleted: false},
		// Group 2: Joe's Pizza — higher transaction count (5 vs 2) wins even over prefixed label.
		{ID: "p-jp-1", Name: "TST* Joe's Pizza #104", Deleted: false},
		{ID: "p-jp-2", Name: "Joes Pizza", Deleted: false},
		// Group 3: Near-name typo match (Starbucks has more transactions than Starbcks -> canonical).
		{ID: "p-sb-1", Name: "Starbucks", Deleted: false},
		{ID: "p-sb-2", Name: "Starbcks", Deleted: false},
		// Group 4: Tied tx count & cleanliness -> shortest display name wins ("Trader Joes" over "Trader Joe's").
		{ID: "p-sh-1", Name: "Trader Joe's", Deleted: false},
		{ID: "p-sh-2", Name: "Trader Joes", Deleted: false},
		// Singleton: should not emit opportunity.
		{ID: "p-solo", Name: "Unique Hardware Store", Deleted: false},
	}
	m.txsByPlan["plan-main"] = []YnabTransaction{
		txWithPayee("t1", "p-bb-1", "Blue Bottle Coffee"),
		txWithPayee("t2", "p-bb-1", "Blue Bottle Coffee"),
		txWithPayee("t3", "p-bb-2", "SQ *BLUE BOTTLE COFFEE"),
		txWithPayee("t4", "p-bb-2", "SQ *BLUE BOTTLE COFFEE"),
		txWithPayee("t5", "p-jp-1", "TST* Joe's Pizza #104"),
		txWithPayee("t6", "p-jp-1", "TST* Joe's Pizza #104"),
		txWithPayee("t7", "p-jp-1", "TST* Joe's Pizza #104"),
		txWithPayee("t8", "p-jp-1", "TST* Joe's Pizza #104"),
		txWithPayee("t9", "p-jp-1", "TST* Joe's Pizza #104"),
		txWithPayee("t10", "p-jp-2", "Joes Pizza"),
		txWithPayee("t11", "p-jp-2", "Joes Pizza"),
		txWithPayee("t12", "p-sb-1", "Starbucks"),
		txWithPayee("t13", "p-sb-1", "Starbucks"),
		txWithPayee("t14", "p-sb-2", "Starbcks"),
		txWithPayee("t15", "p-sh-1", "Trader Joe's"),
		txWithPayee("t16", "p-sh-2", "Trader Joes"),
		// Deleted transaction must not inflate count.
		{ID: "t-del", PayeeID: strP("p-bb-2"), PayeeName: strP("SQ *BLUE BOTTLE COFFEE"), Deleted: true},
	}

	c, _ := m.connector(t, "pat-read")
	opps, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil)
	if err != nil {
		t.Fatalf("DetectHygiene: %v", err)
	}
	if len(opps) != 4 {
		t.Fatalf("got %d opportunities, want 4: %+v", len(opps), opps)
	}

	byCanonical := map[string]shared.CleanupOpportunity{}
	for _, opp := range opps {
		cid, _ := opp.ActionPayload["canonical_payee_id"].(string)
		byCanonical[cid] = opp
	}

	// Group 1: Blue Bottle Coffee wins tie by cleanest name.
	bb, ok := byCanonical["p-bb-1"]
	if !ok {
		t.Fatalf("expected p-bb-1 as canonical on tie, got %+v", byCanonical)
	}
	if bb.Service != YNABServiceID || bb.Kind != "transactions" || bb.CheckID != YNABDuplicatePayeesCheckID || bb.Fingerprint == "" {
		t.Fatalf("bb opp identity = %+v", bb)
	}
	if bb.ActionPayload["plan_id"] != "plan-main" || bb.ActionPayload["canonical_payee_name"] != "Blue Bottle Coffee" {
		t.Fatalf("bb ActionPayload = %+v", bb.ActionPayload)
	}
	if len(bb.Items) != 2 {
		t.Fatalf("bb items = %+v", bb.Items)
	}
	for _, it := range bb.Items {
		if !strings.HasPrefix(it.URL, "https://app.ynab.com/plan-main/payees/") {
			t.Fatalf("expected app.ynab.com link, got %q", it.URL)
		}
		if it.Extra["transactions"] != 2 {
			t.Fatalf("expected tx count 2 in item Extra, got %+v", it.Extra)
		}
	}

	// Group 2: Most transactions wins (p-jp-1 has 5 vs p-jp-2 has 2).
	jp, ok := byCanonical["p-jp-1"]
	if !ok {
		t.Fatalf("expected p-jp-1 as canonical by tx count, got %+v", byCanonical)
	}
	if jp.Items[0].Extra["transactions"] != 5 || jp.Items[1].Extra["transactions"] != 2 {
		t.Fatalf("jp item tx counts = %+v", jp.Items)
	}
	if !strings.Contains(jp.Items[0].Detail, "5 transactions") || !strings.Contains(jp.Items[1].Detail, "2 transactions") {
		t.Fatalf("jp item details = %+v", jp.Items)
	}

	// Group 3: Near-name typo match (Starbucks canonical over Starbcks).
	sb, ok := byCanonical["p-sb-1"]
	if !ok {
		t.Fatalf("expected p-sb-1 as canonical for Starbucks/Starbcks, got %+v", byCanonical)
	}
	if dups, _ := shared.AsStringSlice(sb.ActionPayload["duplicate_payee_ids"]); len(dups) != 1 || dups[0] != "p-sb-2" {
		t.Fatalf("sb dup ids = %+v", sb.ActionPayload["duplicate_payee_ids"])
	}

	// Group 4: Shortest display name wins on tied tx count & cleanliness ("Trader Joes" over "Trader Joe's").
	sh, ok := byCanonical["p-sh-2"]
	if !ok {
		t.Fatalf("expected p-sh-2 ('Trader Joes') as shortest canonical over 'Trader Joe's', got %+v", byCanonical)
	}
	if dups, _ := shared.AsStringSlice(sh.ActionPayload["duplicate_payee_ids"]); len(dups) != 1 || dups[0] != "p-sh-1" {
		t.Fatalf("sh dup ids = %+v", sh.ActionPayload["duplicate_payee_ids"])
	}
}

func TestYNABHygiene_DetectHygiene_RuleOptionsAndIgnoreList(t *testing.T) {
	ctx := context.Background()
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{{"id": "p1", "name": "Budget"}}
	m.payeesByPlan["p1"] = []YnabPayee{
		{ID: "p1", Name: "SQ *Coffee"},
		{ID: "p2", Name: "Coffee"},
		{ID: "p3", Name: "Starbucks"},
		{ID: "p4", Name: "Starbcks"},
		{ID: "p5", Name: "Whole Foods Market"},
		{ID: "p6", Name: "Whole Foods"},
		{ID: "p7", Name: "One-Off A"},
		{ID: "p8", Name: "One-Off B"},
		{ID: "p9", Name: "Ignored Shop"},
		{ID: "p10", Name: "Ignored Shop"},
		{ID: "p11", Name: "SkipByID"},
		{ID: "p12", Name: "SkipByID"},
	}
	m.txsByPlan["p1"] = []YnabTransaction{
		txWithPayee("t1", "p1", "SQ *Coffee"),
		txWithPayee("t2", "p2", "Coffee"),
		txWithPayee("t3", "p3", "Starbucks"),
		txWithPayee("t4", "p4", "Starbcks"),
		txWithPayee("t5", "p5", "Whole Foods Market"),
		txWithPayee("t6", "p6", "Whole Foods"),
		// p7, p8 have 0 transactions.
		txWithPayee("t7", "p9", "Ignored Shop"),
		txWithPayee("t8", "p10", "Ignored Shop"),
		txWithPayee("t9", "p11", "SkipByID"),
		txWithPayee("t10", "p12", "SkipByID"),
	}
	c, _ := m.connector(t, "pat")

	// 1. strip_bank_prefixes: false + min_similarity: 100 -> "SQ *Coffee" vs "Coffee" NOT matched; typos NOT matched.
	opps, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, map[string]any{
		"strip_bank_prefixes": false,
		"min_similarity":      100,
		"ignore_payees":       []string{"Ignored Shop", "p11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Only p11/p12 ignored by p11 ID (Wait: p12 remains alone since p11 is ignored!) -> 0 groups!
	if len(opps) != 0 {
		t.Fatalf("expected 0 opps with strict settings & ignore list, got %+v", opps)
	}

	// 2. strip_bank_prefixes: true + min_similarity: 100 -> "SQ *Coffee" matches "Coffee", typos still excluded, ignore_payees excludes Ignored Shop and SkipByID (p11).
	opps, err = c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, map[string]any{
		"strip_bank_prefixes": true,
		"min_similarity":      100,
		"ignore_payees":       []any{"ignored shop", "p11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(opps) != 1 || opps[0].ActionPayload["canonical_payee_id"] != "p2" {
		t.Fatalf("expected only Coffee group, got %+v", opps)
	}

	// 3. min_similarity: 75 catches Whole Foods Market / Whole Foods, min_transactions: 0 includes 0-tx One-Off A/B.
	opps, err = c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, map[string]any{
		"min_similarity":   75,
		"min_transactions": 0,
		"ignore_payees":    []string{"Ignored Shop", "p11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Expect 3 groups: Coffee (p1/p2), Starbucks (p3/p4), Whole Foods (p5/p6). One-Off A vs B differ only by 1 letter in 8 chars (7/8=0.875) -> also matched!
	// Verify Whole Foods group is present.
	var sawWholeFoods bool
	for _, o := range opps {
		if o.ActionPayload["canonical_payee_id"] == "p6" || o.ActionPayload["canonical_payee_id"] == "p5" {
			sawWholeFoods = true
		}
	}
	if !sawWholeFoods {
		t.Fatalf("expected Whole Foods cluster at min_similarity=75, got %+v", opps)
	}

	// 4. min_transactions: 2 filters out payees with < 2 transactions.
	opps, err = c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, map[string]any{
		"min_transactions": 2,
		"ignore_payees":    []string{"Ignored Shop", "p11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(opps) != 0 {
		t.Fatalf("with min_transactions=2 and 1 tx each, expected 0 opps, got %+v", opps)
	}

	// 5. Invalid rules and unknown checkID return clear sentinel errors.
	badRuleSets := []map[string]any{
		{"min_similarity": 150},
		{"min_similarity": -5},
		{"min_similarity": "high"},
		{"min_transactions": -1},
		{"min_transactions": "two"},
		{"strip_bank_prefixes": "yes"},
		{"ignore_payees": "not-a-slice"},
		{"unknown_rule": true},
	}
	for _, bad := range badRuleSets {
		if _, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, bad); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Errorf("rules %+v err = %v, want ErrHygieneConfig", bad, err)
		}
	}
	if _, err := c.DetectHygiene(ctx, "unknown-check", nil); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("unknown check err = %v, want ErrHygieneCheckNotFound", err)
	}
}

func TestYNABHygiene_TransferAndSystemPayeeProtection(t *testing.T) {
	ctx := context.Background()
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{{"id": "p1", "name": "Checking"}}
	m.payeesByPlan["p1"] = []YnabPayee{
		// Transfer payees (both via transfer_account_id and YNAB name convention).
		{ID: "tr-1", Name: "Transfer : Savings", TransferAccountID: strP("acct-sav")},
		{ID: "tr-2", Name: "Transfer : Emergency", TransferAccountID: strP("acct-emg")},
		{ID: "tr-3", Name: "Transfer: Checking", TransferAccountID: nil},
		{ID: "tr-4", Name: "Transfer: Joint", TransferAccountID: nil},
		// System payees (with similar case so they WOULD cluster if not excluded!).
		{ID: "sys-1", Name: "Starting Balance"},
		{ID: "sys-2", Name: "starting balance"},
		{ID: "sys-3", Name: "Manual Balance Adjustment"},
		{ID: "sys-4", Name: "manual balance adjustment"},
		// Deleted payees (duplicates of each other, must be excluded).
		{ID: "del-1", Name: "Old Shop", Deleted: true},
		{ID: "del-2", Name: "Old Shop", Deleted: true},
		// One legitimate duplicate pair so detection still works alongside protected payees.
		{ID: "ok-1", Name: "Target"},
		{ID: "ok-2", Name: "Target #104"},
	}
	var txs []YnabTransaction
	for _, yp := range m.payeesByPlan["p1"] {
		txs = append(txs, txWithPayee("tx-"+yp.ID, yp.ID, yp.Name))
	}
	m.txsByPlan["p1"] = txs

	c, _ := m.connector(t, "pat")

	// 1. Detection excludes deleted, transfer, and system payees.
	opps, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(opps) != 1 || opps[0].ActionPayload["canonical_payee_id"] != "ok-1" {
		t.Fatalf("expected only legitimate Target duplicate group, got %+v", opps)
	}

	// 2. ApplyHygiene rejects live transfer payee, live system payee, and payload system/transfer payees with ZERO upstream writes!
	badOpps := []struct {
		name string
		opp  shared.CleanupOpportunity
	}{
		{
			name: "canonical is live transfer payee",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":              "p1",
					"canonical_payee_id":   "tr-1",
					"canonical_payee_name": "Target",
					"duplicate_payee_ids":  []string{"ok-2"},
				},
			},
		},
		{
			name: "duplicate is live transfer payee",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":              "p1",
					"canonical_payee_id":   "ok-1",
					"canonical_payee_name": "Target",
					"duplicate_payee_ids":  []string{"tr-2"},
				},
			},
		},
		{
			name: "duplicate is live system payee Starting Balance",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":              "p1",
					"canonical_payee_id":   "ok-1",
					"canonical_payee_name": "Target",
					"duplicate_payee_ids":  []string{"sys-1"},
				},
			},
		},
		{
			name: "duplicate is live system payee Manual Balance Adjustment",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":              "p1",
					"canonical_payee_id":   "ok-1",
					"canonical_payee_name": "Target",
					"duplicate_payee_ids":  []string{"sys-3"},
				},
			},
		},
		{
			name: "payload canonical name is Starting Balance",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":              "p1",
					"canonical_payee_id":   "ok-1",
					"canonical_payee_name": "Starting Balance",
					"duplicate_payee_ids":  []string{"ok-2"},
				},
			},
		},
		{
			name: "custom rename target is Manual Balance Adjustment",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":                     "p1",
					"canonical_payee_id":          "ok-1",
					"canonical_payee_name":        "Target",
					"duplicate_payee_ids":         []string{"ok-2"},
					"new_canonical_payee_name":    "Manual Balance Adjustment",
				},
			},
		},
		{
			name: "custom rename target is Transfer : Savings",
			opp: shared.CleanupOpportunity{
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":                  "p1",
					"canonical_payee_id":       "ok-1",
					"canonical_payee_name":     "Target",
					"duplicate_payee_ids":      []string{"ok-2"},
					"canonical_display_name":   "Transfer : Savings",
				},
			},
		},
	}

	for _, tc := range badOpps {
		if _, err := c.ApplyHygiene(ctx, tc.opp); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Errorf("%s: ApplyHygiene err = %v, want ErrHygieneConfig", tc.name, err)
		}
		if _, err := c.DryRunHygiene(ctx, tc.opp); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Errorf("%s: DryRunHygiene err = %v, want ErrHygieneConfig", tc.name, err)
		}
	}
	m.mu.Lock()
	if len(m.deletedCalls) != 0 || len(m.patchedCalls) != 0 {
		t.Fatalf("protected payees must trigger ZERO upstream writes: deleted=%v patched=%v", m.deletedCalls, m.patchedCalls)
	}
	m.mu.Unlock()
}

func TestYNABHygiene_ApplyHygiene_MergeRenameAndBudgetsFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Primary /plans/{plan_id}/payees path with 2 duplicates + custom display name rename via PATCH.
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{{"id": "plan-1", "name": "Main"}}
	m.payeesByPlan["plan-1"] = []YnabPayee{
		{ID: "c1", Name: "Blue Bottle Cofee"},
		{ID: "d1", Name: "SQ *BLUE BOTTLE COFFEE"},
		{ID: "d2", Name: "TST* Blue Bottle Coffee #12"},
	}
	c, _ := m.connector(t, "pat-write")

	opp := shared.CleanupOpportunity{
		Service: YNABServiceID,
		Kind:    "transactions",
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":                  "plan-1",
			"canonical_payee_id":       "c1",
			"canonical_payee_name":     "Blue Bottle Cofee",
			"duplicate_payee_ids":      []string{"d1", "d2"},
			"canonical_display_name":   "Blue Bottle Coffee",
		},
	}

	// Dry run first: validates without mutating.
	dryRes, err := c.DryRunHygiene(ctx, opp)
	if err != nil {
		t.Fatalf("DryRunHygiene: %v", err)
	}
	if dryRes.Applied || !dryRes.Done || len(dryRes.ModifiedIDs) != 3 || dryRes.Extra["would_rename"] != true {
		t.Fatalf("dryRes = %+v", dryRes)
	}
	m.mu.Lock()
	if len(m.deletedCalls) != 0 || len(m.patchedCalls) != 0 {
		t.Fatalf("dry run must not mutate upstream: deleted=%v patched=%v", m.deletedCalls, m.patchedCalls)
	}
	m.mu.Unlock()

	// Real apply: executes DELETE with replacement_payee_id and PATCH rename.
	res, err := c.ApplyHygiene(ctx, opp)
	if err != nil {
		t.Fatalf("ApplyHygiene: %v", err)
	}
	if !res.Applied || res.AlreadyApplied || !res.Done {
		t.Fatalf("res = %+v", res)
	}
	if len(res.ModifiedIDs) != 3 || res.Extra["merged_count"] != 2 || res.Extra["renamed_canonical"] != true {
		t.Fatalf("res progress = %+v", res)
	}

	m.mu.Lock()
	wantDeletes := []string{
		"DELETE /v1/plans/plan-1/payees/d1?replacement_payee_id=c1",
		"DELETE /v1/plans/plan-1/payees/d2?replacement_payee_id=c1",
	}
	if len(m.deletedCalls) != 2 || m.deletedCalls[0] != wantDeletes[0] || m.deletedCalls[1] != wantDeletes[1] {
		t.Fatalf("deletedCalls = %v, want %v", m.deletedCalls, wantDeletes)
	}
	wantPatch := "PATCH /v1/plans/plan-1/payees/c1 -> Blue Bottle Coffee"
	if len(m.patchedCalls) != 1 || m.patchedCalls[0] != wantPatch {
		t.Fatalf("patchedCalls = %v, want [%s]", m.patchedCalls, wantPatch)
	}
	m.mu.Unlock()

	// 2. Legacy /budgets/{budget_id}/payees fallback for custom endpoints/mocks.
	mLegacy := newYNABMockServer(t, "/v1")
	mLegacy.useBudgetsOnly = true
	mLegacy.plans = []map[string]any{{"id": "b-legacy", "name": "Legacy"}}
	mLegacy.payeesByPlan["b-legacy"] = []YnabPayee{
		{ID: "c1", Name: "Target"},
		{ID: "d1", Name: "Target #99"},
	}
	cLegacy, _ := mLegacy.connector(t, "pat-legacy")
	legacyOpp := shared.CleanupOpportunity{
		Service: YNABServiceID,
		Kind:    "transactions",
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":                  "b-legacy",
			"canonical_payee_id":       "c1",
			"canonical_payee_name":     "Target",
			"duplicate_payee_ids":      []string{"d1"},
			"new_canonical_payee_name": "Target Store",
		},
	}
	lres, err := cLegacy.ApplyHygiene(ctx, legacyOpp)
	if err != nil || !lres.Applied {
		t.Fatalf("legacy ApplyHygiene = (%+v, %v)", lres, err)
	}
	mLegacy.mu.Lock()
	if len(mLegacy.deletedCalls) != 1 || mLegacy.deletedCalls[0] != "DELETE /v1/budgets/b-legacy/payees/d1?replacement_payee_id=c1" {
		t.Fatalf("legacy deletedCalls = %v", mLegacy.deletedCalls)
	}
	if len(mLegacy.patchedCalls) != 1 || mLegacy.patchedCalls[0] != "PATCH /v1/budgets/b-legacy/payees/c1 -> Target Store" {
		t.Fatalf("legacy patchedCalls = %v", mLegacy.patchedCalls)
	}
	mLegacy.mu.Unlock()
}

func TestYNABHygiene_ApplyHygiene_404Idempotency(t *testing.T) {
	ctx := context.Background()

	// 1. Duplicate already marked deleted=true in live GET /payees -> AlreadyApplied=true, zero DELETE calls.
	m1 := newYNABMockServer(t, "/v1")
	m1.plans = []map[string]any{{"id": "p1"}}
	m1.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Coffee"},
		{ID: "d1", Name: "SQ *Coffee", Deleted: true},
	}
	c1, _ := m1.connector(t, "pat")
	opp := shared.CleanupOpportunity{
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":              "p1",
			"canonical_payee_id":   "c1",
			"canonical_payee_name": "Coffee",
			"duplicate_payee_ids":  []string{"d1"},
		},
	}
	res1, err := c1.ApplyHygiene(ctx, opp)
	if err != nil {
		t.Fatalf("already deleted ApplyHygiene: %v", err)
	}
	if !res1.Applied || !res1.AlreadyApplied || !res1.Done || res1.Extra["already_deleted_count"] != 1 {
		t.Fatalf("res1 = %+v", res1)
	}
	if len(m1.deletedCalls) != 0 {
		t.Fatalf("already deleted payee must not issue DELETE: %v", m1.deletedCalls)
	}

	// 2. Upstream DELETE returns 404 for one of two duplicates -> partial idempotent success.
	m2 := newYNABMockServer(t, "/v1")
	m2.plans = []map[string]any{{"id": "p1"}}
	m2.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Coffee"},
		{ID: "d1", Name: "SQ *Coffee"},
		{ID: "d2", Name: "TST* Coffee"},
	}
	m2.deleteStatusByID["d1"] = http.StatusNotFound
	c2, _ := m2.connector(t, "pat")
	opp2 := shared.CleanupOpportunity{
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":              "p1",
			"canonical_payee_id":   "c1",
			"canonical_payee_name": "Coffee",
			"duplicate_payee_ids":  []string{"d1", "d2"},
		},
	}
	res2, err := c2.ApplyHygiene(ctx, opp2)
	if err != nil {
		t.Fatalf("mixed 404 ApplyHygiene: %v", err)
	}
	if !res2.Applied || res2.AlreadyApplied || !res2.Done || res2.Extra["merged_count"] != 1 || res2.Extra["already_deleted_count"] != 1 {
		t.Fatalf("res2 = %+v", res2)
	}

	// 3. Upstream DELETE returns 404 for ALL duplicates -> AlreadyApplied=true.
	m3 := newYNABMockServer(t, "/v1")
	m3.plans = []map[string]any{{"id": "p1"}}
	m3.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Coffee"},
		{ID: "d1", Name: "SQ *Coffee"},
		{ID: "d2", Name: "TST* Coffee"},
	}
	m3.deleteStatusByID["d1"] = http.StatusNotFound
	m3.deleteStatusByID["d2"] = http.StatusNotFound
	c3, _ := m3.connector(t, "pat")
	res3, err := c3.ApplyHygiene(ctx, opp2)
	if err != nil {
		t.Fatalf("all-404 ApplyHygiene: %v", err)
	}
	if !res3.Applied || !res3.AlreadyApplied || !res3.Done || res3.Extra["merged_count"] != 0 || res3.Extra["already_deleted_count"] != 2 {
		t.Fatalf("res3 = %+v", res3)
	}
}

func TestYNABHygiene_ApplyHygiene_429RetryAfterAndPartialProgress(t *testing.T) {
	ctx := context.Background()

	// 1. 429 on very first DELETE -> surfaces *shared.HygieneRetryAfter with exact RetryAfter.
	m1 := newYNABMockServer(t, "/v1")
	m1.plans = []map[string]any{{"id": "p1"}}
	m1.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Target"},
		{ID: "d1", Name: "Target #1"},
	}
	m1.deleteFailOnCall = 1
	m1.deleteRetryAfter = "7"
	c1, _ := m1.connector(t, "pat")
	opp1 := shared.CleanupOpportunity{
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":              "p1",
			"canonical_payee_id":   "c1",
			"canonical_payee_name": "Target",
			"duplicate_payee_ids":  []string{"d1"},
		},
	}
	res1, err := c1.ApplyHygiene(ctx, opp1)
	var hra *shared.HygieneRetryAfter
	if !errors.As(err, &hra) || hra.After != 7*time.Second {
		t.Fatalf("first-call 429 err = %v, want HygieneRetryAfter(7s)", err)
	}
	if res1.RetryAfter != 7*time.Second || res1.Applied || res1.Extra["rate_limited"] != true {
		t.Fatalf("res1 = %+v", res1)
	}

	// 2. Partial progress: dup1 succeeds (200), dup2 hits 429 Retry-After: 4 -> returns partial progress + NextCursor,
	// then resuming with cursor finishes dup2 WITHOUT re-deleting dup1!
	m2 := newYNABMockServer(t, "/v1")
	m2.plans = []map[string]any{{"id": "p1"}}
	m2.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Target"},
		{ID: "d1", Name: "Target #1"},
		{ID: "d2", Name: "Target #2"},
	}
	m2.deleteFailOnCall = 2
	m2.deleteRetryAfter = "4"
	c2, _ := m2.connector(t, "pat")
	opp2 := shared.CleanupOpportunity{
		CheckID: YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{
			"plan_id":              "p1",
			"canonical_payee_id":   "c1",
			"canonical_payee_name": "Target",
			"duplicate_payee_ids":  []string{"d1", "d2"},
		},
	}

	step1, err := c2.ApplyHygiene(ctx, opp2)
	if err != nil {
		t.Fatalf("partial 429 step1 unexpected err = %v", err)
	}
	if !step1.Applied || step1.Done || step1.NextCursor == "" || step1.RetryAfter != 4*time.Second {
		t.Fatalf("step1 = %+v", step1)
	}
	if len(step1.ModifiedIDs) != 1 || step1.ModifiedIDs[0] != "d1" {
		t.Fatalf("step1 ModifiedIDs = %v", step1.ModifiedIDs)
	}
	if step1.Extra["merged_count"] != 1 || step1.Extra["remaining_count"] != 1 || step1.Extra["rate_limited"] != true {
		t.Fatalf("step1 Extra = %+v", step1.Extra)
	}

	// Clear 429 and resume with cursor.
	m2.mu.Lock()
	m2.deleteFailOnCall = 0
	callsBeforeResume := len(m2.deletedCalls)
	m2.mu.Unlock()

	step2Ctx := shared.WithHygieneApplyCursor(ctx, step1.NextCursor)
	step2, err := c2.ApplyHygiene(step2Ctx, opp2)
	if err != nil {
		t.Fatalf("resume step2: %v", err)
	}
	if !step2.Applied || !step2.Done || len(step2.ModifiedIDs) != 2 || step2.ModifiedIDs[0] != "d1" || step2.ModifiedIDs[1] != "d2" {
		t.Fatalf("step2 = %+v", step2)
	}
	if step2.Extra["merged_count"] != 2 || step2.Extra["remaining_count"] != nil {
		t.Fatalf("step2 Extra = %+v", step2.Extra)
	}
	m2.mu.Lock()
	if len(m2.deletedCalls) != callsBeforeResume+1 || !strings.Contains(m2.deletedCalls[callsBeforeResume], "/d2?") {
		t.Fatalf("resume must only DELETE d2, got %v", m2.deletedCalls)
	}
	m2.mu.Unlock()

	// 3. HTTP-date and fallback Retry-After parsing unit checks.
	hDate := http.Header{}
	hDate.Set("Retry-After", time.Now().Add(12*time.Second).UTC().Format(http.TimeFormat))
	if d := parseYNABRetryAfter(hDate, time.Now()); d < 8*time.Second || d > 15*time.Second {
		t.Fatalf("HTTP-date Retry-After = %v", d)
	}
	if d := parseYNABRetryAfter(http.Header{}, time.Now()); d != 0 {
		t.Fatalf("missing Retry-After = %v, want 0", d)
	}
}

func TestYNABHygiene_ReadOnlyTokenErrorHandling(t *testing.T) {
	ctx := context.Background()
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{{"id": "p1", "name": "Checking"}}
	m.payeesByPlan["p1"] = []YnabPayee{
		{ID: "c1", Name: "Blue Bottle Coffee"},
		{ID: "d1", Name: "SQ *Blue Bottle Coffee"},
	}
	m.txsByPlan["p1"] = []YnabTransaction{
		txWithPayee("t1", "c1", "Blue Bottle Coffee"),
		txWithPayee("t2", "d1", "SQ *Blue Bottle Coffee"),
	}
	// Simulate read-only YNAB Personal Access Token: GET succeeds, DELETE/PATCH returns 403 Forbidden.
	m.writeStatusOverride = http.StatusForbidden
	m.writeBodyOverride = `{"error":{"id":"403.2","name":"not_authorized","detail":"You do not have permission to perform this operation."}}`

	c, _ := m.connector(t, "read-only-pat")

	// Detection works cleanly with a read-only token.
	opps, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene with read-only token = (%+v, %v)", opps, err)
	}

	// Apply fails cleanly as terminal (ErrYNABWriteForbidden wrapped in shared.ErrHygieneConfig) with actionable message.
	_, err = c.ApplyHygiene(ctx, opps[0])
	if !errors.Is(err, ErrYNABWriteForbidden) || !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("ApplyHygiene read-only err = %v, want ErrYNABWriteForbidden + ErrHygieneConfig", err)
	}
	if !strings.Contains(err.Error(), "write permission") {
		t.Fatalf("expected actionable write-permission message, got %q", err.Error())
	}

	// Agent library reads (ListUserTransactions) remain unaffected and read-only.
	txs, _, err := c.ListUserTransactions(ctx)
	if err != nil || len(txs) != 2 || txs[0].Merchant != "Blue Bottle Coffee" {
		t.Fatalf("ListUserTransactions with read-only token = (%+v, %v)", txs, err)
	}

	// 401 on write also returns terminal kinds.ErrUnauthorized.
	m.mu.Lock()
	m.writeStatusOverride = http.StatusUnauthorized
	m.mu.Unlock()
	if _, err := c.ApplyHygiene(ctx, opps[0]); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("401 write err = %v, want ErrUnauthorized", err)
	}
}

func TestYNABHygiene_MultiPlanFingerprintAndBudgetLimitAndErrors(t *testing.T) {
	ctx := context.Background()

	// 1. Two plans with identical payee IDs must produce distinct per-plan fingerprints.
	m := newYNABMockServer(t, "/v1")
	m.plans = []map[string]any{
		{"id": "plan-a", "name": "Plan A"},
		{"id": "plan-b", "name": "Plan B"},
	}
	for _, pid := range []string{"plan-a", "plan-b"} {
		m.payeesByPlan[pid] = []YnabPayee{
			{ID: "same-c", Name: "Coffee"},
			{ID: "same-d", Name: "SQ *Coffee"},
		}
		m.txsByPlan[pid] = []YnabTransaction{
			txWithPayee("t1", "same-c", "Coffee"),
			txWithPayee("t2", "same-d", "SQ *Coffee"),
		}
	}
	c, _ := m.connector(t, "pat")
	opps, err := c.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil)
	if err != nil || len(opps) != 2 {
		t.Fatalf("multi-plan opps = (%+v, %v)", opps, err)
	}
	if opps[0].Fingerprint == opps[1].Fingerprint {
		t.Fatalf("different plans must not share fingerprint: %q", opps[0].Fingerprint)
	}

	// 2. ynabBudgetLimit caps plans at 5.
	mLim := newYNABMockServer(t, "/v1")
	for i := 1; i <= 7; i++ {
		pid := fmt.Sprintf("plan-%d", i)
		mLim.plans = append(mLim.plans, map[string]any{"id": pid, "name": pid})
		mLim.payeesByPlan[pid] = []YnabPayee{{ID: "c", Name: "Coffee"}, {ID: "d", Name: "SQ *Coffee"}}
		mLim.txsByPlan[pid] = []YnabTransaction{txWithPayee("t1", "c", "Coffee"), txWithPayee("t2", "d", "SQ *Coffee")}
	}
	cLim, _ := mLim.connector(t, "pat")
	limOpps, err := cLim.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil)
	if err != nil || len(limOpps) != ynabBudgetLimit {
		t.Fatalf("budget limit opps = (%d, %v), want %d", len(limOpps), err, ynabBudgetLimit)
	}

	// 3. ApplyHygiene error edges: missing token, bad checkID, malformed payload, partial 500 error.
	cNoTok := NewYNABConnector(newTestHost("https://aegis.example.com"))
	if _, err := cNoTok.DetectHygiene(ctx, YNABDuplicatePayeesCheckID, nil); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("no token detect err = %v, want ErrUnauthorized", err)
	}
	if _, err := cNoTok.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: YNABDuplicatePayeesCheckID}); !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("nil payload err = %v, want ErrHygieneConfig", err)
	}
	if _, err := cNoTok.ApplyHygiene(ctx, shared.CleanupOpportunity{
		CheckID:       YNABDuplicatePayeesCheckID,
		ActionPayload: map[string]any{"plan_id": "p1", "canonical_payee_id": "c1", "duplicate_payee_ids": []string{"d1"}},
	}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("no token apply err = %v, want ErrUnauthorized", err)
	}
	if _, err := c.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check apply err = %v, want ErrHygieneCheckNotFound", err)
	}
	if _, err := c.DryRunHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check dry-run err = %v, want ErrHygieneCheckNotFound", err)
	}

	// Verify urlencode path safety in ynabPayeeAppURL.
	if got := ynabPayeeAppURL("plan with space", "id/1"); got != "https://app.ynab.com/plan%20with%20space/payees/id%2F1" {
		t.Fatalf("ynabPayeeAppURL = %q", got)
	}
	_ = strconv.Itoa(1)
}
