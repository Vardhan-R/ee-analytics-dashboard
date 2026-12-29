package ado

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func guid(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i) }

func TestResolveIdentitiesBatches(t *testing.T) {
	var ids []string
	for i := 1; i <= 120; i++ {
		ids = append(ids, guid(i))
	}
	// Noise that must never reach the wire: blanks, non-GUIDs (one of which
	// would split into two IDs) and repeats in another case or with padding.
	input := append([]string{"", "  ", "not-a-guid", guid(998) + "," + guid(999), strings.ToUpper(guid(1))}, ids...)
	input = append(input, guid(60), " "+guid(120)+" ")

	c, rec := newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/contoso/_apis/identities" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var items []string
		for _, id := range strings.Split(r.URL.Query().Get("identityIds"), ",") {
			if strings.HasSuffix(id, "0") { // the service answers null for an ID it does not know
				items = append(items, "null")
				continue
			}
			items = append(items, fmt.Sprintf(`{"id":%q,"providerDisplayName":"User %s"}`, id, id[:8]))
		}
		writeJSON(w, fmt.Sprintf(`{"count":%d,"value":[%s]}`, len(items), strings.Join(items, ",")))
	})
	got, err := c.ResolveIdentities(ctx, input)
	if err != nil {
		t.Fatal(err)
	}

	var want []call
	for _, batch := range [][]string{ids[:50], ids[50:100], ids[100:]} {
		want = append(want, call{
			Host: "vssps.dev.azure.com", Path: "/contoso/_apis/identities", RawPath: "/contoso/_apis/identities", Accept: "application/json",
			Query: url.Values{"identityIds": {strings.Join(batch, ",")}, "queryMembership": {"None"}, "api-version": {"7.1"}},
		})
	}
	assertEqual(t, "calls", rec.all(), want)

	var wantIDs, gotIDs []string
	for _, id := range ids {
		if !strings.HasSuffix(id, "0") {
			wantIDs = append(wantIDs, id)
		}
	}
	for _, id := range got {
		gotIDs = append(gotIDs, id.ID)
	}
	if len(wantIDs) != 113 {
		t.Fatalf("test setup: %d known identities, expected 113", len(wantIDs))
	}
	assertEqual(t, "resolved IDs", gotIDs, wantIDs)
	assertEqual(t, "display name", got[0].DisplayName, "User 00000001")
}

func TestResolveIdentitiesFields(t *testing.T) {
	const tenant, objectID = "72f988bf-86f1-41af-91ab-2d7cd011db47", "9b2f4c1e-0000-4000-8000-0123456789ab"
	body := `{"count":4,"value":[
	  {"id":"11111111-1111-1111-1111-111111111111",
	   "descriptor":"Microsoft.IdentityModel.Claims.ClaimsIdentity;` + tenant + `\\alice@example.com","subjectDescriptor":"aad.QWxpY2U",
	   "providerDisplayName":"Alice Example","customDisplayName":"Alice (custom)","isActive":true,"isContainer":false,"members":[],"memberOf":[],
	   "properties":{"SchemaClassName":{"$type":"System.String","$value":"User"},"Description":{"$type":"System.String","$value":""},
	     "Domain":{"$type":"System.String","$value":"` + tenant + `"},"Account":{"$type":"System.String","$value":"alice@example.com"},
	     "Mail":{"$type":"System.String","$value":"Alice.Example@example.com"},
	     "http://schemas.microsoft.com/identity/claims/objectidentifier":{"$type":"System.String","$value":"` + objectID + `"}},
	   "resourceVersion":2,"metaTypeId":0},
	  null,
	  {"id":"33333333-3333-3333-3333-333333333333","descriptor":"Microsoft.TeamFoundation.Identity;S-1-9-1551374245-1","subjectDescriptor":"vssgp.Uy0x",
	   "providerDisplayName":"[My Project]\\Reviewers","isActive":true,"isContainer":true,
	   "properties":{"SchemaClassName":{"$type":"System.String","$value":"Group"},"Account":{"$type":"System.String","$value":"Reviewers"}}},
	  {"id":"55555555-5555-5555-5555-555555555555","descriptor":"Microsoft.TeamFoundation.ServiceIdentity;abc:Build:def",
	   "customDisplayName":"My Project Build Service (contoso)","isActive":false,"properties":null}]}`
	c, rec := newClient(t, legacyOrg, 0, serve(map[string]string{"/_apis/identities": body}))
	got, err := c.ResolveIdentities(ctx, []string{alice.ID, guid(7), "33333333-3333-3333-3333-333333333333", "55555555-5555-5555-5555-555555555555"})
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "identities", got, []Identity{
		{ID: alice.ID, Descriptor: `Microsoft.IdentityModel.Claims.ClaimsIdentity;` + tenant + `\alice@example.com`, SubjectDescriptor: "aad.QWxpY2U",
			DisplayName: "Alice Example", Account: "alice@example.com", Mail: "Alice.Example@example.com",
			EntraObjectID: objectID, TenantID: tenant, SchemaClass: "User", IsActive: true},
		{ID: "33333333-3333-3333-3333-333333333333", Descriptor: "Microsoft.TeamFoundation.Identity;S-1-9-1551374245-1", SubjectDescriptor: "vssgp.Uy0x",
			DisplayName: `[My Project]\Reviewers`, Account: "Reviewers", SchemaClass: "Group", IsActive: true, IsContainer: true},
		{ID: "55555555-5555-5555-5555-555555555555", Descriptor: "Microsoft.TeamFoundation.ServiceIdentity;abc:Build:def",
			DisplayName: "My Project Build Service (contoso)"},
	})
	calls := rec.all()
	if len(calls) != 1 || calls[0].Host != "contoso.vssps.visualstudio.com" || calls[0].Path != "/_apis/identities" {
		t.Errorf("legacy identity host: got calls %+v", calls)
	}
}

func TestTenantOf(t *testing.T) {
	const tenant = "72f988bf-86f1-41af-91ab-2d7cd011db47"
	for descriptor, want := range map[string]string{
		`Microsoft.IdentityModel.Claims.ClaimsIdentity;` + tenant + `\alice@example.com`:  tenant,
		`Microsoft.IdentityModel.Claims.ClaimsIdentity;Windows Live ID\alice@example.com`: "",
		`Microsoft.IdentityModel.Claims.ClaimsIdentity;alice@example.com`:                 "",
		`Microsoft.TeamFoundation.Identity;` + tenant + `\x`:                              "",
		`aad.QWxpY2U`: "",
		``:            "",
	} {
		if got := tenantOf(descriptor); got != want {
			t.Errorf("tenantOf(%q) = %q, want %q", descriptor, got, want)
		}
	}
}

func TestResolveIdentitiesEdges(t *testing.T) {
	c, rec := newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("identityIds"), guid(51)) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSON(w, `{"count":0,"value":[]}`)
	})
	got, err := c.ResolveIdentities(ctx, []string{"", "nobody", "1,2"})
	if err != nil || got == nil || len(got) != 0 || len(rec.all()) != 0 {
		t.Errorf("nothing resolvable: %#v, %v after %d requests; want an empty non-nil slice and no request", got, err, len(rec.all()))
	}

	var ids []string
	for i := 1; i <= 60; i++ {
		ids = append(ids, guid(i))
	}
	got, err = c.ResolveIdentities(ctx, ids)
	if err == nil || got != nil || !strings.HasPrefix(err.Error(), "ado: resolve identities: ") {
		t.Errorf("failing second batch: %v, %v; want a wrapped error and no partial result", got, err)
	}
}
