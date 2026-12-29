package hookhealth

import (
	"strings"
	"testing"
)

func TestAnalyzeApertureConfig_AllBranches(t *testing.T) {
	const base = "https://aegis.example.ts.net"

	codes := func(raw string) map[string]bool {
		out := map[string]bool{}
		for _, iss := range analyzeApertureConfig([]byte(raw), base) {
			out[iss.Code] = true
		}
		return out
	}

	// 1. Not valid JSON object.
	if !codes("{not-json")["config_not_json"] {
		t.Fatal("expected config_not_json")
	}
	// 2. hooks is not an object.
	if !codes(`{"hooks":"bad"}`)["hooks_not_object"] {
		t.Fatal("expected hooks_not_object")
	}
	// 3. Empty document or non-hook object -> no_hooks.
	if !codes(`{}`)["no_hooks"] {
		t.Fatal("expected no_hooks on empty doc")
	}
	if !codes(`{"grants":[]}`)["no_hooks"] {
		t.Fatal("expected no_hooks when bare probe fails")
	}
	// 4. Non-object hook entry + legacy Guardian name + legacy Guardian URL + mismatch + missing pre-request hook.
	c4 := codes(`{
		"hooks": {
			"bad": "not-an-obj",
			"guardian-hook": {"url": "https://guardian.example.ts.net/v1/pre-request/"}
		}
	}`)
	for _, want := range []string{"hook_not_object", "legacy_hook_name", "legacy_hook_url"} {
		if !c4[want] {
			t.Fatalf("missing %s in %+v", want, c4)
		}
	}

	// 5. Valid policy with hook_url_mismatch, no_pre_request_hook, and grants send_hooks.
	c5 := codes(`{
		"hooks": {
			"other": {"url": "https://other.example.com/v1/pre-request"}
		},
		"grants": [
			{"app": {"name": "aperture"}, "send_hooks": ["unknown"]},
			{"app": {"name": "other-app"}, "send_hooks": []}
		]
	}`)
	if !c5["hook_url_mismatch"] || !c5["grants_missing_pre_request"] {
		t.Fatalf("c5 = %+v, want hook_url_mismatch + grants_missing_pre_request", c5)
	}

	// 6. Bare hooks map with exact pre-request URL (missing apikey info) and no_pre_request_hook when path differs.
	c6 := codes(`{
		"aegis": {"url": "https://aegis.example.ts.net/v1/pre-request"}
	}`)
	if !c6["hook_missing_apikey"] || c6["no_pre_request_hook"] {
		t.Fatalf("bare hooks map c6 = %+v, want hook_missing_apikey and no no_pre_request_hook", c6)
	}

	// 7. Expected hook config JSON embeds the base URL cleanly.
	exp := expectedApertureHookConfig(base)
	if !strings.Contains(string(exp), base+"/v1/pre-request") {
		t.Fatalf("expectedApertureHookConfig = %q", string(exp))
	}
}
