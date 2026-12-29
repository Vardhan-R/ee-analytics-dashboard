package ado

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// claimsPrefix starts the descriptor of an identity backed by a directory:
// Microsoft.IdentityModel.Claims.ClaimsIdentity;{tenantId}\{upn}.
const claimsPrefix = "Microsoft.IdentityModel.Claims.ClaimsIdentity;"

// Identity is a full identity record from the identity service.
type Identity struct {
	ID, Descriptor, SubjectDescriptor, DisplayName string
	Account, Mail, EntraObjectID, TenantID         string // TenantID parsed from the descriptor when it is an AAD claims identity
	SchemaClass                                    string
	IsActive, IsContainer                          bool
}

type wireIdentity struct {
	ID                  string `json:"id"`
	Descriptor          string `json:"descriptor"`
	SubjectDescriptor   string `json:"subjectDescriptor"`
	ProviderDisplayName string `json:"providerDisplayName"`
	CustomDisplayName   string `json:"customDisplayName"`
	IsActive            bool   `json:"isActive"`
	IsContainer         bool   `json:"isContainer"`
	Properties          struct {
		Account     scalar `json:"Account"`
		Mail        scalar `json:"Mail"`
		SchemaClass scalar `json:"SchemaClassName"`
		ObjectID    scalar `json:"http://schemas.microsoft.com/identity/claims/objectidentifier"`
	} `json:"properties"`
}

func (w *wireIdentity) export() Identity {
	p := w.Properties
	return Identity{
		ID: w.ID, Descriptor: w.Descriptor, SubjectDescriptor: w.SubjectDescriptor,
		DisplayName: cmp.Or(w.ProviderDisplayName, w.CustomDisplayName),
		Account:     string(p.Account), Mail: string(p.Mail), EntraObjectID: string(p.ObjectID),
		TenantID: tenantOf(w.Descriptor), SchemaClass: string(p.SchemaClass),
		IsActive: w.IsActive, IsContainer: w.IsContainer,
	}
}

// tenantOf extracts the directory tenant from a claims-identity descriptor,
// or "" when the identity is not directory-backed.
func tenantOf(descriptor string) string {
	rest, ok := strings.CutPrefix(descriptor, claimsPrefix)
	if !ok {
		return ""
	}
	tenant, _, ok := strings.Cut(rest, `\`)
	if !ok || !guidRE.MatchString(tenant) {
		return ""
	}
	return tenant
}

// ResolveIdentities looks up identities by ID in batches of 50. Duplicate IDs
// are sent once, values that are not GUIDs are skipped, and IDs the service
// does not know are simply missing from the result, so callers must match
// results by ID rather than by position.
func (c *Client) ResolveIdentities(ctx context.Context, ids []string) ([]Identity, error) {
	seen := make(map[string]bool, len(ids))
	var want []string
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if guidRE.MatchString(id) && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	out := make([]Identity, 0, len(want))
	for batch := range slices.Chunk(want, identityBatch) {
		q := url.Values{"identityIds": {strings.Join(batch, ",")}, "queryMembership": {"None"}}
		var page listOf[*wireIdentity] // unknown IDs come back as null entries
		if _, err := c.get(ctx, c.identityURL+"/_apis/identities", q, &page); err != nil {
			return nil, fmt.Errorf("ado: resolve identities: %w", err)
		}
		for _, w := range page.Value {
			if w != nil && w.ID != "" {
				out = append(out, w.export())
			}
		}
	}
	return out, nil
}
