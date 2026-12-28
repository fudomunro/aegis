package kinds

import (
	"slices"
	"testing"
	"time"
)

func makeServiceContact(service, id, name, org string, emails, phones, handles []string, extra map[string]any) Contact {
	c := NewContact(service, service, id, name, emails, phones)
	c.Organization = org
	c.Handles = handles
	if len(c.Sources) > 0 && len(extra) > 0 {
		c.Sources[0].Extra = map[string]any{}
		for k, v := range extra {
			c.Sources[0].Extra[k] = v
		}
	}
	if len(extra) > 0 {
		c.Extra = map[string]any{}
		for k, v := range extra {
			c.Extra[k] = v
		}
	}
	return c
}

func TestFindDuplicateContacts_MatchKeysAndConfidence(t *testing.T) {
	cases := []struct {
		name           string
		contacts       []Contact
		opts           ContactDuplicateOptions
		wantGroups     int
		wantCanonID    string
		wantReasons    []string
		wantConfidence string
	}{
		{
			name: "shared email normalizes case and whitespace",
			contacts: []Contact{
				makeServiceContact("google", "people/1", "Ada Lovelace", "Analytical Engines", []string{"Ada@Example.com"}, []string{"+15550100"}, nil, nil),
				makeServiceContact("google", "people/2", "Ada L.", "", []string{"  ada@example.COM "}, nil, nil, nil),
				makeServiceContact("google", "people/3", "Grace Hopper", "USN", []string{"grace@example.com"}, nil, nil, nil),
			},
			opts:           DefaultContactDedupeOptions(),
			wantGroups:     1,
			wantCanonID:    "people/1",
			wantReasons:    []string{ContactDuplicateReasonEmail},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
		{
			name: "shared phone strips formatting punctuation",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Bob Builder", "", nil, []string{"+1 (555) 234-5678"}, nil, nil),
				makeServiceContact("google", "p2", "Robert Builder", "Acme", []string{"bob@acme.example"}, []string{"+1-555-234-5678"}, nil, nil),
			},
			opts:           DefaultContactDedupeOptions(),
			wantGroups:     1,
			wantCanonID:    "p2",
			wantReasons:    []string{ContactDuplicateReasonPhone},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
		{
			name: "shared handle strips leading at sign and folds case",
			contacts: []Contact{
				makeServiceContact("dav-contacts", "a.vcf", "Sam One", "", nil, nil, []string{"@SamDev"}, nil),
				makeServiceContact("dav-contacts", "b.vcf", "Sam Two", "Labs", nil, nil, []string{"samdev"}, nil),
			},
			opts:           DefaultContactDedupeOptions(),
			wantGroups:     1,
			wantCanonID:    "b.vcf",
			wantReasons:    []string{ContactDuplicateReasonHandle},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
		{
			name: "shared email disabled keeps cards separate",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Ada Lovelace", "", []string{"ada@example.com"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Ada Lovelace", "", []string{"ada@example.com"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchUIDs:                 true,
				MatchEmails:               false,
				MatchPhones:               true,
				MatchHandles:              true,
				MatchNames:                false,
				RequireOrganizationOnName: true,
			},
			wantGroups: 0,
		},
		{
			name: "shared durable vCard UID joins drifted emails",
			contacts: []Contact{
				makeServiceContact("dav-contacts", "a.vcf", "Ada Lovelace", "", []string{"ada@old.example"}, nil, nil, map[string]any{"uid": "uid-ada"}),
				makeServiceContact("dav-contacts", "b.vcf", "Ada Lovelace", "", []string{"ada@new.example"}, nil, nil, map[string]any{"uid": "uid-ada"}),
			},
			opts:           DefaultContactDedupeOptions(),
			wantGroups:     1,
			wantCanonID:    "a.vcf",
			wantReasons:    []string{ContactDuplicateReasonUID},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
		{
			name: "filename fallback uid does not act as durable UID",
			contacts: []Contact{
				makeServiceContact("dav-contacts", "alex-1.vcf", "Alex Kim", "", []string{"alex1@example.com"}, nil, nil, map[string]any{"uid": "alex-1.vcf"}),
				makeServiceContact("dav-contacts", "alex-2.vcf", "Alex Kim", "", []string{"alex2@example.com"}, nil, nil, map[string]any{"uid": "alex-2.vcf"}),
			},
			opts:       DefaultContactDedupeOptions(),
			wantGroups: 0,
		},
		{
			name: "union-find chains email and phone across three cards",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Sam One", "", []string{"sam@example.com"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Sam Two", "Acme", []string{"sam@example.com"}, []string{"+15559990000"}, nil, nil),
				makeServiceContact("google", "p3", "Samuel Three", "", nil, []string{"+1 (555) 999-0000"}, nil, nil),
			},
			opts:           DefaultContactDedupeOptions(),
			wantGroups:     1,
			wantCanonID:    "p2",
			wantReasons:    []string{ContactDuplicateReasonEmail, ContactDuplicateReasonPhone},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
		{
			name: "guarded name match disabled by default keeps distinct Alex Kim separate",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "Acme", []string{"alex1@example.com"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "Acme", []string{"alex2@example.com"}, nil, nil, nil),
			},
			opts:       DefaultContactDedupeOptions(),
			wantGroups: 0,
		},
		{
			name: "guarded name match with org requirement matches same name and same org",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "Acme Corp", []string{"alex@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p2", "  alex   kim ", " acme corp ", []string{"akim@acme.example"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchEmails:               true,
				MatchPhones:               true,
				MatchHandles:              true,
				MatchNames:                true,
				RequireOrganizationOnName: true,
			},
			wantGroups:     1,
			wantCanonID:    "p1",
			wantReasons:    []string{ContactDuplicateReasonName},
			wantConfidence: ContactDuplicateConfidenceReview,
		},
		{
			name: "guarded name match with org requirement rejects different organizations",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "Acme", []string{"alex@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "Globex", []string{"alex@globex.example"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchEmails:               true,
				MatchPhones:               true,
				MatchHandles:              true,
				MatchNames:                true,
				RequireOrganizationOnName: true,
			},
			wantGroups: 0,
		},
		{
			name: "guarded name match with org requirement rejects missing organization",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "Acme", []string{"alex@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "", []string{"alex@home.example"}, nil, nil, nil),
				makeServiceContact("google", "p3", "Alex Kim", "", nil, nil, nil, nil),
				makeServiceContact("google", "p4", "Alex Kim", "", nil, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchEmails:               true,
				MatchPhones:               true,
				MatchHandles:              true,
				MatchNames:                true,
				RequireOrganizationOnName: true,
			},
			wantGroups: 0,
		},
		{
			name: "guarded name match without org requirement matches same display name as review tier",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "", []string{"alex1@example.com"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "", []string{"alex2@example.com"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchNames:                true,
				RequireOrganizationOnName: false,
			},
			wantGroups:     1,
			wantCanonID:    "p1",
			wantReasons:    []string{ContactDuplicateReasonName},
			wantConfidence: ContactDuplicateConfidenceReview,
		},
		{
			name: "guarded name match requires non-empty display name",
			contacts: []Contact{
				makeServiceContact("google", "p1", "   ", "Acme", nil, nil, nil, nil),
				makeServiceContact("google", "p2", "", "Acme", nil, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchNames:                true,
				RequireOrganizationOnName: false,
			},
			wantGroups: 0,
		},
		{
			name: "guarded name match with org or corporate email domain guard matches corporate domain",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "", []string{"alex@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "", []string{"akim@acme.example"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchNames:                   true,
				RequireOrganizationOnName:    false,
				RequireOrgOrEmailDomainOnName: true,
			},
			wantGroups:     1,
			wantCanonID:    "p1",
			wantReasons:    []string{ContactDuplicateReasonName},
			wantConfidence: ContactDuplicateConfidenceReview,
		},
		{
			name: "guarded name match with org or domain guard rejects shared free webmail domain",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "", []string{"alex.kim@gmail.com"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "", []string{"akim88@gmail.com"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchNames:                   true,
				RequireOrganizationOnName:    false,
				RequireOrgOrEmailDomainOnName: true,
			},
			wantGroups: 0,
		},
		{
			name: "MinConfidence high filters out name-only review matches",
			contacts: []Contact{
				makeServiceContact("google", "p1", "Alex Kim", "Acme", []string{"alex1@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p2", "Alex Kim", "Acme", []string{"alex2@acme.example"}, nil, nil, nil),
				makeServiceContact("google", "p3", "Grace Hopper", "USN", []string{"grace@example.com"}, nil, nil, nil),
				makeServiceContact("google", "p4", "Grace H.", "", []string{"grace@example.com"}, nil, nil, nil),
			},
			opts: ContactDuplicateOptions{
				MatchEmails:               true,
				MatchPhones:               true,
				MatchHandles:              true,
				MatchNames:                true,
				RequireOrganizationOnName: true,
				MinConfidence:             ContactDuplicateConfidenceHigh,
			},
			wantGroups:     1,
			wantCanonID:    "p3",
			wantReasons:    []string{ContactDuplicateReasonEmail},
			wantConfidence: ContactDuplicateConfidenceHigh,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			groups := FindDuplicateContacts(tc.contacts, tc.opts)
			if len(groups) != tc.wantGroups {
				t.Fatalf("got %d groups, want %d: %+v", len(groups), tc.wantGroups, groups)
			}
			if tc.wantGroups == 0 {
				return
			}
			g := groups[0]
			if gotID := ContactServiceLocalID(g.Canonical, tc.opts.ServiceID); gotID != tc.wantCanonID {
				t.Fatalf("canonical = %q, want %q (group=%+v)", gotID, tc.wantCanonID, g)
			}
			if !slices.Equal(g.Reasons, tc.wantReasons) {
				t.Fatalf("reasons = %v, want %v", g.Reasons, tc.wantReasons)
			}
			if g.Confidence != tc.wantConfidence {
				t.Fatalf("confidence = %q, want %q", g.Confidence, tc.wantConfidence)
			}
			// Reversed input order must produce identical output.
			rev := make([]Contact, len(tc.contacts))
			for i := range tc.contacts {
				rev[len(tc.contacts)-1-i] = tc.contacts[i]
			}
			revGroups := FindDuplicateContacts(rev, tc.opts)
			if len(revGroups) != len(groups) {
				t.Fatalf("reversed input produced %d groups, want %d", len(revGroups), len(groups))
			}
			if ContactServiceLocalID(revGroups[0].Canonical, tc.opts.ServiceID) != tc.wantCanonID {
				t.Fatalf("reversed canonical = %q, want %q", ContactServiceLocalID(revGroups[0].Canonical, tc.opts.ServiceID), tc.wantCanonID)
			}
			if !slices.Equal(revGroups[0].Reasons, tc.wantReasons) || revGroups[0].Confidence != tc.wantConfidence {
				t.Fatalf("reversed group = %+v, want reasons=%v conf=%s", revGroups[0], tc.wantReasons, tc.wantConfidence)
			}
		})
	}
}

func TestSelectCanonicalContact_PrefersFieldsDurableUIDAndNewestUpdate(t *testing.T) {
	t1 := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC)

	// 1. Most populated fields wins.
	richer := makeServiceContact("google", "rich", "Ada Lovelace", "Analytical Engines",
		[]string{"ada@example.com"}, []string{"+15550100"}, nil, nil)
	poorer := makeServiceContact("google", "poor", "Ada L.", "",
		[]string{"ada@example.com"}, nil, nil, nil)
	if got := SelectCanonicalContact([]Contact{poorer, richer}); ContactServiceLocalID(got, "google") != "rich" {
		t.Fatalf("expected richer card, got %+v", got)
	}

	// 2. Tied on fields -> durable vCard UID beats filename fallback UID.
	withDurableUID := makeServiceContact("dav-contacts", "a.vcf", "Ada Lovelace", "",
		[]string{"ada@example.com"}, nil, nil, map[string]any{"uid": "uid-ada"})
	withFilenameUID := makeServiceContact("dav-contacts", "b.vcf", "Ada Lovelace", "",
		[]string{"ada@example.com"}, nil, nil, map[string]any{"uid": "b.vcf"})
	if got := SelectCanonicalContact([]Contact{withFilenameUID, withDurableUID}); ContactServiceLocalID(got, "dav-contacts") != "a.vcf" {
		t.Fatalf("expected durable vCard UID card, got %+v", got)
	}

	// 3. Tied on fields and UID -> newest update wins.
	newer := makeServiceContact("google", "new", "Ada Lovelace", "",
		[]string{"ada@example.com"}, nil, nil, map[string]any{"updated_at": t2.Format(time.RFC3339)})
	older := makeServiceContact("google", "old", "Ada Lovelace", "",
		[]string{"ada@example.com"}, nil, nil, map[string]any{"updated_at": t1.Format(time.RFC3339)})
	if got := SelectCanonicalContact([]Contact{older, newer}); ContactServiceLocalID(got, "google") != "new" {
		t.Fatalf("expected newer updated_at card, got %+v", got)
	}
}

func TestMergeContactPreview_UnionsFieldsAndPreservesIdentity(t *testing.T) {
	canonical := makeServiceContact("dav-contacts", "ada.vcf", "Ada Lovelace", "",
		[]string{"Ada@Example.com"}, nil, nil, map[string]any{"uid": "uid-ada", "explicit_uid": true})
	dup1 := makeServiceContact("dav-contacts", "ada-work.vcf", "Ada L.", "Analytical Engines",
		[]string{"ada@example.com", "ada@work.example"}, []string{"+1 (555) 123-4567"}, []string{"@ada"}, map[string]any{"uid": "uid-ada-2"})
	dup2 := makeServiceContact("dav-contacts", "ada-mobile.vcf", "", "",
		nil, []string{"+1-555-999-0000"}, []string{"ada.l"}, nil)

	merged := MergeContactPreview(canonical, []Contact{dup1, dup2})
	if merged.Name != "Ada Lovelace" {
		t.Fatalf("merged name = %q, want Ada Lovelace", merged.Name)
	}
	if merged.Organization != "Analytical Engines" {
		t.Fatalf("merged org = %q, want Analytical Engines", merged.Organization)
	}
	wantEmails := []string{"ada@example.com", "ada@work.example"}
	if !slices.Equal(merged.Emails, wantEmails) {
		t.Fatalf("merged emails = %v, want %v", merged.Emails, wantEmails)
	}
	wantPhones := []string{"+15551234567", "+15559990000"}
	if !slices.Equal(merged.Phones, wantPhones) {
		t.Fatalf("merged phones = %v, want %v", merged.Phones, wantPhones)
	}
	wantHandles := []string{"ada", "ada.l"}
	if !slices.Equal(merged.Handles, wantHandles) {
		t.Fatalf("merged handles = %v, want %v", merged.Handles, wantHandles)
	}
	if ContactUID(merged) != "uid-ada" {
		t.Fatalf("merged uid = %q, want uid-ada", ContactUID(merged))
	}
	if !ContactFieldsDiffer(canonical, merged) {
		t.Fatal("expected ContactFieldsDiffer to report true when fields added")
	}
	if ContactFieldsDiffer(merged, merged) {
		t.Fatal("expected ContactFieldsDiffer to report false for identical contacts")
	}
}

func TestFindDuplicateContacts_EmptyAndEdgeHelpers(t *testing.T) {
	if got := FindDuplicateContacts(nil, DefaultContactDedupeOptions()); got != nil {
		t.Fatalf("nil contacts = %+v, want nil", got)
	}
	single := []Contact{makeServiceContact("google", "p1", "Solo", "", []string{"solo@example.com"}, nil, nil, nil)}
	if got := FindDuplicateContacts(single, DefaultContactDedupeOptions()); got != nil {
		t.Fatalf("single contact = %+v, want nil", got)
	}

	unnamed := Contact{}
	if ContactDisplayLabel(unnamed) != "Unnamed contact" {
		t.Fatalf("empty label = %q", ContactDisplayLabel(unnamed))
	}
	phoneOnly := Contact{Phones: []string{"+15550100"}}
	if ContactDisplayLabel(phoneOnly) != "+15550100" {
		t.Fatalf("phone label = %q", ContactDisplayLabel(phoneOnly))
	}
	handleOnly := Contact{Handles: []string{"ada"}}
	if ContactDisplayLabel(handleOnly) != "@ada" {
		t.Fatalf("handle label = %q", ContactDisplayLabel(handleOnly))
	}
	idOnly := Contact{Sources: []ContactSource{{Service: "google", ID: "people/x"}}}
	if ContactDisplayLabel(idOnly) != "people/x" {
		t.Fatalf("id label = %q", ContactDisplayLabel(idOnly))
	}

	// Duplicate IDs in the input list must not form a self-duplicate group.
	dupSameID := []Contact{
		makeServiceContact("google", "p1", "Ada", "", []string{"ada@example.com"}, nil, nil, nil),
		makeServiceContact("google", "p1", "Ada", "", []string{"ada@example.com"}, nil, nil, nil),
	}
	if got := FindDuplicateContacts(dupSameID, DefaultContactDedupeOptions()); len(got) != 0 {
		t.Fatalf("same service-local ID must not self-match: %+v", got)
	}
}
