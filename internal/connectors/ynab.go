package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// YNABConnector lists budget transactions from the YNAB API and implements
// TransactionProvider (issue #141). Auth is a Personal Access Token in service
// headers (Authorization: Bearer …) or a stored OAuth token. Amounts arrive as
// YNAB milliunits and are emitted as signed decimal strings — never floats.
// Agent/proxy surface stays strictly read-only; admin-gated duplicate-payee
// hygiene is implemented in ynab_hygiene.go (issue #436).
type YNABConnector struct {
	host Host
}

// NewYNABConnector creates a connector wired to the given Host (issue #15 seam).
func NewYNABConnector(host Host) *YNABConnector {
	return &YNABConnector{host: host}
}

const (
	YNABServiceID   = "ynab"
	YNABServiceName = "YNAB"
	// ynabBudgetLimit bounds how many budgets contribute transactions.
	ynabBudgetLimit = 5
	// ynabLibraryCap is the safety bound on mapped line items. YNAB's
	// transactions endpoint returns the full history in one response (no
	// page size), so we map everything then keep the newest when over cap.
	ynabLibraryCap = 5000
	// ynabPayeePageCap and ynabPayeeMaxCount bound payee pagination loops
	// against custom or paginated endpoints.
	ynabPayeePageCap = 50
	ynabPayeeMaxCount = 10000
)

// YnabUpstreamBase returns the configured YNAB API base.
func (c *YNABConnector) YnabUpstreamBase() string {
	if c == nil || c.host == nil {
		return "https://api.ynab.com/v1"
	}
	return c.host.UpstreamBaseFor(YNABServiceID, "https://api.ynab.com/v1")
}

// Capabilities returns YNAB transaction operations reachable through the proxy.
func (c *YNABConnector) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{
		Kinds: []shared.KindCapability{
			{
				Name:        "transactions",
				Description: "YNAB budget transactions — line items with amount, payee, category, account ref (no full account numbers)",
				Operations: []shared.Operation{
					{
						Name:        "list_budgets",
						Description: "List the user's budgets (permission key: transactions)",
						Method:      "GET",
						Path:        "/budgets",
						Response: shared.ResponseSpec{
							Description: "Budget list",
							Fields:      []string{"data.budgets"},
						},
					},
					{
						Name:        "list_accounts",
						Description: "List accounts for one budget (display name, type, last4 — never full numbers)",
						Method:      "GET",
						Path:        "/budgets/{budget_id}/accounts",
						Parameters: []shared.Parameter{
							{Name: "budget_id", In: "path", Type: "string", Description: "YNAB budget UUID or last-used", Required: true},
						},
						Response: shared.ResponseSpec{
							Description: "Account list",
							Fields:      []string{"data.accounts"},
						},
					},
					{
						Name:        "list_transactions",
						Description: "List budget transactions (permission key: transactions)",
						Method:      "GET",
						Path:        "/budgets/{budget_id}/transactions",
						Parameters: []shared.Parameter{
							{Name: "budget_id", In: "path", Type: "string", Description: "YNAB budget UUID or last-used", Required: true},
							{Name: "since_date", In: "query", Type: "string", Description: "Only transactions on/after this date (YYYY-MM-DD)"},
							{Name: "type", In: "query", Type: "string", Description: "unapproved or categorized"},
						},
						Response: shared.ResponseSpec{
							Description: "Raw YNAB transaction list; prefer GET /me/transactions for neutral values",
							Fields:      []string{"data.transactions"},
						},
					},
				},
			},
		},
	}
}

// SystemInstructions returns the agent hint when YNAB is referenced.
func (c *YNABConnector) SystemInstructions(baseURL string) string {
	root := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`When the user's request involves YNAB (budgets, categorized spending), use Aegis's unified data API. Do not call api.ynab.com directly and never ask the user for a Personal Access Token.

GET %s/me/transactions — money questions ("did we go over on groceries?", "what did we spend on restaurants?") merged with any imported Quicken files. Amounts are signed decimal strings (negative = outflow). Filter with after/before/account/q/currency. When permission is "summary", only category/month totals are available — do not request line items.

sources[] records where each transaction lives for sync.`, root)
}

// HandleProxy forwards YNAB API paths through the shared connector pipeline.
// Transaction listings come back in the neutral library shape; every other
// payload keeps the upstream bytes.
func (c *YNABConnector) HandleProxy(w http.ResponseWriter, r *http.Request, remainingPath string) {
	RunProxy(c.host, w, r, remainingPath, ProxyOpts{
		serviceID:    YNABServiceID,
		displayName:  YNABServiceName,
		defaultBase:  "https://api.ynab.com/v1",
		defaultTTL:   60 * time.Second,
		token:        c.YnabToken,
		missingToken: "no valid YNAB token — set Authorization header on the ynab service or authorize at /v1/auth/" + YNABServiceID + "/login",
		transform:    c.TransformProxyResponse,
	})
}

// TransformProxyResponse maps a YNAB transaction listing to the neutral
// library shape. Anything else returns nil so the shared pipeline passes the
// upstream bytes through unchanged — including error pages, which are not
// JSON and must not be re-marshaled.
func (c *YNABConnector) TransformProxyResponse(method, path string, data []byte, logger *slog.Logger) any {
	if method != http.MethodGet || !strings.HasSuffix(strings.TrimRight(path, "/"), "/transactions") {
		return nil
	}
	var raw YnabTransactionsResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	var accounts []YNABAccount
	// Account names may already be embedded on each row.
	list := make([]kinds.Transaction, 0, len(raw.Data.Transactions))
	for _, t := range raw.Data.Transactions {
		if t.Deleted {
			continue
		}
		list = append(list, c.NeutralTransaction("", accounts, t))
	}
	return kinds.TransactionList{Transactions: list, LibraryListMeta: kinds.LibraryListMeta{Total: len(list), Synced: true}}
}

// YnabToken resolves the Authorization token from static headers or OAuth.
func (c *YNABConnector) YnabToken(logger *slog.Logger) string {
	if c == nil || c.host == nil {
		return ""
	}
	if v := serviceHeader(c.host, YNABServiceID, "Authorization"); v != "" {
		if strings.HasPrefix(strings.ToLower(v), "bearer ") {
			return strings.TrimSpace(v[len("bearer "):])
		}
		return v
	}
	if v := serviceHeader(c.host, YNABServiceID, "X-YNAB-Token"); v != "" {
		return v
	}
	return c.host.GetValidToken(YNABServiceID, logger)
}

// APIGet performs a GET against the YNAB API and decodes into out.
func (c *YNABConnector) APIGet(ctx context.Context, logger *slog.Logger, path string, query url.Values, out any) error {
	token := c.YnabToken(logger)
	if token == "" {
		return kinds.ErrUnauthorized
	}
	u := c.YnabUpstreamBase() + path
	if encoded := query.Encode(); encoded != "" {
		u += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return kinds.ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ynab %s returned %d", path, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

// ynabBudget is the subset of a YNAB plan/budget we need.
type ynabBudget struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Deleted        bool   `json:"deleted"`
	CurrencyFormat *struct {
		ISOCode string `json:"iso_code"`
	} `json:"currency_format"`
}

// YnabPayee is the subset of a YNAB payee we need for listing and hygiene.
type YnabPayee struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Deleted           bool    `json:"deleted"`
	TransferAccountID *string `json:"transfer_account_id"`
}

// YnabPlanPayees groups payees fetched for one configured YNAB plan/budget.
type YnabPlanPayees struct {
	PlanID   string      `json:"plan_id"`
	PlanName string      `json:"plan_name,omitempty"`
	Payees   []YnabPayee `json:"payees"`
}

// YNABAccount is the subset of a YNAB account we need. Never store or emit
// full account numbers — YNAB gives display names / last4 style fields.
type YNABAccount struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	// Last4 is not part of the public YNAB account shape; some imports carry
	// it in note/memo fields. Left empty unless a provider field supplies it.
	Last4    string `json:"-"`
	Closed   bool   `json:"closed"`
	OnBudget bool   `json:"on_budget"`
	Debt     bool   `json:"debt"`
}

// YnabTransaction is the subset of a YNAB transaction we map to neutral form.
type YnabTransaction struct {
	ID                    string  `json:"id"`
	Date                  string  `json:"date"`
	Amount                int64   `json:"amount"`
	Memo                  *string `json:"memo"`
	PayeeID               *string `json:"payee_id"`
	PayeeName             *string `json:"payee_name"`
	CategoryID            *string `json:"category_id"`
	CategoryName          *string `json:"category_name"`
	AccountID             string  `json:"account_id"`
	AccountName           string  `json:"account_name"`
	Cleared               string  `json:"cleared"`
	Approved              bool    `json:"approved"`
	Deleted               bool    `json:"deleted"`
	ImportID              *string `json:"import_id"`
	TransferAccountID     *string `json:"transfer_account_id"`
	TransferTransactionID *string `json:"transfer_transaction_id"`
	MatchedTransactionID  *string `json:"matched_transaction_id"`
	// Subtransactions are YNAB splits. We take their categories but not their
	// amounts — the parent total stays intact and agents dig into YNAB for
	// exact per-category splits.
	Subtransactions []YnabSubtransaction `json:"subtransactions"`
}

// YnabSubtransaction is one YNAB split line (categories only in Aegis).
type YnabSubtransaction struct {
	ID           string  `json:"id"`
	Amount       int64   `json:"amount"`
	CategoryID   *string `json:"category_id"`
	CategoryName *string `json:"category_name"`
	PayeeName    *string `json:"payee_name"`
	Memo         *string `json:"memo"`
}

// YnabCategories collects parent + split categories, skipping YNAB's
// placeholder "Split" label. Order follows parent then splits.
func YnabCategories(t YnabTransaction) []string {
	seen := map[string]bool{}
	var out []string
	add := func(raw *string) {
		if raw == nil {
			return
		}
		s := strings.TrimSpace(*raw)
		if s == "" || strings.EqualFold(s, "Split") {
			return
		}
		k := strings.ToLower(s)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, s)
	}
	add(t.CategoryName)
	for _, sub := range t.Subtransactions {
		add(sub.CategoryName)
	}
	return out
}

type BudgetsResponse struct {
	Data struct {
		Budgets []ynabBudget `json:"budgets"`
	} `json:"data"`
}

// YnabPlansResponse decodes either YNAB /plans (data.plans) or /budgets
// (data.budgets) payloads into one slice.
type YnabPlansResponse struct {
	Data struct {
		Plans   []ynabBudget `json:"plans"`
		Budgets []ynabBudget `json:"budgets"`
	} `json:"data"`
}

// All returns whichever plan/budget list was populated in data.
func (r YnabPlansResponse) All() []ynabBudget {
	if len(r.Data.Plans) > 0 {
		return r.Data.Plans
	}
	return r.Data.Budgets
}

type YNABAccountsResponse struct {
	Data struct {
		Accounts []YNABAccount `json:"accounts"`
	} `json:"data"`
}

type YnabTransactionsResponse struct {
	Data struct {
		Transactions    []YnabTransaction `json:"transactions"`
		ServerKnowledge int64             `json:"server_knowledge"`
	} `json:"data"`
}

// YnabPayeesResponse is the YNAB payees listing envelope. Custom or paginated
// endpoints may supply next_cursor (queried as ?cursor=…) or next_page
// (queried as ?page=…).
type YnabPayeesResponse struct {
	Data struct {
		Payees          []YnabPayee `json:"payees"`
		ServerKnowledge int64       `json:"server_knowledge"`
		NextCursor      string      `json:"next_cursor"`
		NextPage        int         `json:"next_page"`
	} `json:"data"`
}

// YNABAccountByName maps account id → neutral account ref.
func YNABAccountRef(accounts []YNABAccount, id, fallbackName string) *kinds.TransactionAccount {
	for _, a := range accounts {
		if a.ID == id {
			return &kinds.TransactionAccount{
				Name:  a.Name,
				Type:  a.Type,
				Last4: a.Last4,
			}
		}
	}
	name := strings.TrimSpace(fallbackName)
	if name == "" {
		return nil
	}
	return &kinds.TransactionAccount{Name: name}
}

// NeutralTransaction maps one YNAB row to the neutral model.
func (c *YNABConnector) NeutralTransaction(budgetID string, accounts []YNABAccount, t YnabTransaction) kinds.Transaction {
	return c.NeutralTransactionCurrency(budgetID, accounts, t, "USD")
}

// NeutralTransactionCurrency maps one YNAB row using a budget currency code.
func (c *YNABConnector) NeutralTransactionCurrency(budgetID string, accounts []YNABAccount, t YnabTransaction, currency string) kinds.Transaction {
	amount := kinds.FormatMilliunitsAmount(t.Amount)
	status := kinds.TransactionStatusPosted
	if strings.EqualFold(t.Cleared, "uncleared") {
		status = kinds.TransactionStatusPending
	}
	merchant := ""
	if t.PayeeName != nil {
		merchant = strings.TrimSpace(*t.PayeeName)
	}
	// Splits contribute categories only — parent amount stays intact.
	categories := YnabCategories(t)
	memo := ""
	if t.Memo != nil {
		memo = strings.TrimSpace(*t.Memo)
	}
	entityID := ""
	if t.ImportID != nil {
		entityID = strings.TrimSpace(*t.ImportID)
	}
	if entityID == "" {
		entityID = strings.TrimSpace(t.ID)
	}
	posted := t.Date
	if day := kinds.NormalizeTransactionDate(posted); day != "" {
		posted = day
	}
	if currency == "" {
		currency = "USD"
	}
	extra := map[string]any{
		"budget_id": budgetID,
		"cleared":   t.Cleared,
		"approved":  t.Approved,
	}
	if t.ImportID != nil && strings.TrimSpace(*t.ImportID) != "" {
		extra["import_id"] = strings.TrimSpace(*t.ImportID)
	}
	if t.PayeeID != nil && strings.TrimSpace(*t.PayeeID) != "" {
		extra["payee_id"] = strings.TrimSpace(*t.PayeeID)
	}
	if t.CategoryID != nil && strings.TrimSpace(*t.CategoryID) != "" {
		extra["category_id"] = strings.TrimSpace(*t.CategoryID)
	}
	if t.TransferAccountID != nil && strings.TrimSpace(*t.TransferAccountID) != "" {
		extra["transfer_account_id"] = strings.TrimSpace(*t.TransferAccountID)
	}
	description := merchant
	if description == "" {
		description = memo
	}
	deep := fmt.Sprintf("https://app.ynab.com/budgets/%s/transactions/%s", url.PathEscape(budgetID), url.PathEscape(t.ID))
	out := kinds.NewTransaction(YNABServiceID, YNABServiceName, t.ID, kinds.Transaction{
		PostedAt:    posted,
		Amount:      amount,
		Currency:    currency,
		Description: description,
		Merchant:    merchant,
		Category:    categories,
		Memo:        memo,
		Account:     YNABAccountRef(accounts, t.AccountID, t.AccountName),
		Status:      status,
		EntityID:    entityID,
		Extra:       extra,
	})
	if len(out.Sources) == 1 {
		out.Sources[0].URL = deep
		out.Sources[0].AccountID = t.AccountID
		out.Sources[0].Extra = shared.CloneHygieneMap(extra)
	}
	return out
}

// ListUserTransactions fetches YNAB transactions across the user's budgets.
func (c *YNABConnector) ListUserTransactions(ctx context.Context) (transactions []kinds.Transaction, truncated bool, err error) {
	logger := slog.With("service", YNABServiceID)
	token := c.YnabToken(logger)
	if token == "" {
		return nil, false, kinds.ErrUnauthorized
	}

	budgets, err := c.listYNABPlansRaw(ctx, logger, false)
	if err != nil {
		return nil, false, err
	}
	if len(budgets) == 0 {
		return nil, false, nil
	}
	if len(budgets) > ynabBudgetLimit {
		truncated = true
		budgets = budgets[:ynabBudgetLimit]
	}

	// Collect every mapped row from every budget first. The YNAB
	// transactions endpoint is unpaginated — filtering to "first N" in API
	// order dropped recent charges whenever the payload was oldest-first.
	var all []kinds.Transaction
	for _, b := range budgets {
		currency := "USD"
		if b.CurrencyFormat != nil && strings.TrimSpace(b.CurrencyFormat.ISOCode) != "" {
			currency = strings.TrimSpace(b.CurrencyFormat.ISOCode)
		}
		var accountsResp YNABAccountsResponse
		accounts := []YNABAccount{}
		if err := c.APIGet(ctx, logger, "/budgets/"+url.PathEscape(b.ID)+"/accounts", nil, &accountsResp); err != nil && err != kinds.ErrUnauthorized {
			logger.Warn("ynab accounts fetch failed", "budget", b.ID, "error", err)
		} else if err == kinds.ErrUnauthorized {
			return nil, false, err
		} else {
			accounts = accountsResp.Data.Accounts
		}

		var txResp YnabTransactionsResponse
		if err := c.APIGet(ctx, logger, "/budgets/"+url.PathEscape(b.ID)+"/transactions", nil, &txResp); err != nil {
			if err == kinds.ErrUnauthorized {
				return nil, false, err
			}
			logger.Warn("ynab transactions fetch failed", "budget", b.ID, "error", err)
			continue
		}
		for _, t := range txResp.Data.Transactions {
			if t.Deleted {
				continue
			}
			all = append(all, c.NeutralTransactionCurrency(b.ID, accounts, t, currency))
		}
	}

	// Newest first, then keep the most recent window.
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].PostedAt > all[j].PostedAt
	})
	if len(all) > ynabLibraryCap {
		truncated = true
		all = all[:ynabLibraryCap]
	}
	return all, truncated, nil
}

// ListPayees fetches all payees for one YNAB plan/budget. It queries
// GET /plans/{plan_id}/payees first and falls back to GET /budgets/{budget_id}/payees
// on 404/405 for legacy custom endpoints and mocks.
func (c *YNABConnector) ListPayees(ctx context.Context, planID string) ([]YnabPayee, error) {
	logger := slog.With("service", YNABServiceID)
	if c.YnabToken(logger) == "" {
		return nil, kinds.ErrUnauthorized
	}
	payees, _, err := c.listPlanPayeesWithPrefix(ctx, logger, planID)
	return payees, err
}

// ListUserPayees fetches payees for each configured YNAB plan/budget
// (respecting ynabBudgetLimit).
func (c *YNABConnector) ListUserPayees(ctx context.Context) ([]YnabPlanPayees, error) {
	logger := slog.With("service", YNABServiceID)
	if c.YnabToken(logger) == "" {
		return nil, kinds.ErrUnauthorized
	}
	plans, err := c.listYNABPlansRaw(ctx, logger, true)
	if err != nil {
		return nil, err
	}
	if len(plans) > ynabBudgetLimit {
		plans = plans[:ynabBudgetLimit]
	}
	out := make([]YnabPlanPayees, 0, len(plans))
	for _, p := range plans {
		payees, _, perr := c.listPlanPayeesWithPrefix(ctx, logger, p.ID)
		if perr != nil {
			return nil, perr
		}
		out = append(out, YnabPlanPayees{
			PlanID:   p.ID,
			PlanName: p.Name,
			Payees:   payees,
		})
	}
	return out, nil
}

// listYNABPlansRaw fetches non-deleted plans/budgets from YNAB. When preferPlans
// is true it queries GET /plans first (falling back to GET /budgets on 404/405);
// otherwise it queries GET /budgets first (falling back to GET /plans on 404/405).
// Both data.plans and data.budgets response envelopes are accepted.
func (c *YNABConnector) listYNABPlansRaw(ctx context.Context, logger *slog.Logger, preferPlans bool) ([]ynabBudget, error) {
	paths := []string{"/budgets", "/plans"}
	if preferPlans {
		paths = []string{"/plans", "/budgets"}
	}
	var lastErr error
	for i, path := range paths {
		var resp YnabPlansResponse
		err := c.APIGetStatus(ctx, logger, path, nil, &resp)
		if err == nil {
			raw := resp.All()
			out := make([]ynabBudget, 0, len(raw))
			for _, b := range raw {
				if b.Deleted || strings.TrimSpace(b.ID) == "" {
					continue
				}
				out = append(out, b)
			}
			return out, nil
		}
		lastErr = err
		if i == 0 && isYNABPathUnsupported(err) {
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

// listPlanPayeesWithPrefix fetches payees for planID, trying /plans/{id}/payees
// first and falling back to /budgets/{id}/payees on 404/405. Returns the working
// resource prefix ("plans" or "budgets") so follow-up write paths stay consistent.
func (c *YNABConnector) listPlanPayeesWithPrefix(ctx context.Context, logger *slog.Logger, planID string) ([]YnabPayee, string, error) {
	planID = strings.TrimSpace(planID)
	if planID == "" {
		return nil, "", fmt.Errorf("ynab plan_id is required")
	}
	escaped := url.PathEscape(planID)
	var lastErr error
	for _, prefix := range []string{"plans", "budgets"} {
		payees, err := c.fetchPayeesPaginated(ctx, logger, "/"+prefix+"/"+escaped+"/payees")
		if err == nil {
			return payees, prefix, nil
		}
		lastErr = err
		if isYNABPathUnsupported(err) {
			continue
		}
		return nil, "", err
	}
	return nil, "", lastErr
}

func (c *YNABConnector) fetchPayeesPaginated(ctx context.Context, logger *slog.Logger, path string) ([]YnabPayee, error) {
	var out []YnabPayee
	seen := make(map[string]bool)
	cursor := ""
	page := 0

	for iter := 0; iter < ynabPayeePageCap && len(out) < ynabPayeeMaxCount; iter++ {
		var query url.Values
		if cursor != "" {
			query = url.Values{"cursor": {cursor}}
		} else if page > 0 {
			query = url.Values{"page": {fmt.Sprintf("%d", page)}}
		}
		var resp YnabPayeesResponse
		if err := c.APIGetStatus(ctx, logger, path, query, &resp); err != nil {
			return nil, err
		}
		for _, p := range resp.Data.Payees {
			id := strings.TrimSpace(p.ID)
			if id != "" {
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			out = append(out, p)
			if len(out) >= ynabPayeeMaxCount {
				break
			}
		}
		nextCursor := strings.TrimSpace(resp.Data.NextCursor)
		if nextCursor != "" && nextCursor != cursor {
			cursor = nextCursor
			page = 0
			continue
		}
		if resp.Data.NextPage > 0 && resp.Data.NextPage > page {
			cursor = ""
			page = resp.Data.NextPage
			continue
		}
		break
	}
	return out, nil
}

// listPlanTransactionsWithPrefix fetches transactions for planID, trying
// preferredPrefix first and falling back between /plans/{id}/transactions and
// /budgets/{id}/transactions on 404/405.
func (c *YNABConnector) listPlanTransactionsWithPrefix(ctx context.Context, logger *slog.Logger, planID, preferredPrefix string) ([]YnabTransaction, error) {
	planID = strings.TrimSpace(planID)
	if planID == "" {
		return nil, fmt.Errorf("ynab plan_id is required")
	}
	first := "plans"
	second := "budgets"
	if preferredPrefix == "budgets" {
		first = "budgets"
		second = "plans"
	}
	escaped := url.PathEscape(planID)
	var lastErr error
	for i, prefix := range []string{first, second} {
		var resp YnabTransactionsResponse
		err := c.APIGetStatus(ctx, logger, "/"+prefix+"/"+escaped+"/transactions", nil, &resp)
		if err == nil {
			return resp.Data.Transactions, nil
		}
		lastErr = err
		if i == 0 && isYNABPathUnsupported(err) {
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

type ynabHTTPError struct {
	path       string
	statusCode int
	retryAfter time.Duration
	detail     string
}

func (e *ynabHTTPError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf("ynab %s returned %d: %s", e.path, e.statusCode, e.detail)
	}
	return fmt.Sprintf("ynab %s returned %d", e.path, e.statusCode)
}

func isYNABPathUnsupported(err error) bool {
	var he *ynabHTTPError
	if !errors.As(err, &he) {
		return false
	}
	return he.statusCode == http.StatusNotFound || he.statusCode == http.StatusMethodNotAllowed
}

func isYNABUnauthorizedOrForbiddenRead(err error) bool {
	var he *ynabHTTPError
	if !errors.As(err, &he) {
		return false
	}
	return he.statusCode == http.StatusUnauthorized || he.statusCode == http.StatusForbidden
}

func ynabErrorDetail(body []byte) string {
	var env struct {
		Error struct {
			Name   string `json:"name"`
			Detail string `json:"detail"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil {
		if d := strings.TrimSpace(env.Error.Detail); d != "" {
			return d
		}
		if n := strings.TrimSpace(env.Error.Name); n != "" {
			return n
		}
	}
	return ""
}

// APIGetStatus performs a GET against the YNAB API preserving HTTP status and
// Retry-After metadata for hygiene classification and /plans ↔ /budgets fallback.
func (c *YNABConnector) APIGetStatus(ctx context.Context, logger *slog.Logger, path string, query url.Values, out any) error {
	token := c.YnabToken(logger)
	if token == "" {
		return kinds.ErrUnauthorized
	}
	u := strings.TrimRight(c.YnabUpstreamBase(), "/") + path
	if encoded := query.Encode(); encoded != "" {
		u += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return kinds.ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return &ynabHTTPError{
			path:       path,
			statusCode: resp.StatusCode,
			retryAfter: parseYNABRetryAfter(resp.Header, time.Now()),
			detail:     ynabErrorDetail(body),
		}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// Ensure the connector implements the required interfaces at compile time.
var (
	_ ServiceConnector          = (*YNABConnector)(nil)
	_ kinds.TransactionProvider = (*YNABConnector)(nil)
)
