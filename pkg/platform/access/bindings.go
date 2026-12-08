package access

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const maxAuthorityStringBytes = 1024

func validAuthorityString(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= maxAuthorityStringBytes && !strings.ContainsRune(value, 0)
}

// ValidateBindings validates exact group identities and bounded scope values.
// Empty team/namespace lists are valid deny-all bindings; empty optional
// environment/module lists are unrestricted for legacy configurations.
func ValidateBindings(bindings []Binding) error {
	for i, b := range bindings {
		if !validAuthorityString(b.Group) || b.Group == "*" || !validRole(b.Role) {
			return fmt.Errorf("invalid binding %d", i)
		}
		for _, scopes := range [][]string{b.Teams, b.Namespaces, b.Environments, b.Modules} {
			for _, scope := range scopes {
				if !validAuthorityString(scope) {
					return fmt.Errorf("invalid scope in binding %d", i)
				}
			}
		}
	}
	return nil
}

// AuthorizeBindings revalidates a verified identity against current bindings
// without discovery or network access. The caller must obtain Principal from
// authentication or an integrity-protected stored grant, never client input.
// Missing or expired identity lifetimes deny in every mode.
func AuthorizeBindings(bindings []Binding, p Principal, action Action, team, namespace string, requestedBy ...string) error {
	if len(requestedBy) > 1 {
		return ErrForbidden
	}
	r := Request{Action: action, Team: team, Namespace: namespace}
	if len(requestedBy) == 1 {
		r.RequestedBy = requestedBy[0]
	}
	return AuthorizeBindingsRequest(bindings, p, r)
}

// AuthorizeBindingsRequest revalidates current grants across every requested
// scope. Restricted environment/module grants require a concrete request value.
// Only admins or approvers with trusted policy evidence may self approve.
func AuthorizeBindingsRequest(bindings []Binding, p Principal, r Request) error {
	if err := ValidateBindings(bindings); err != nil {
		return err
	}
	if !validAuthorityString(p.Subject) || p.ExpiresAt.IsZero() || !p.ExpiresAt.After(time.Now()) || !validAuthorityString(r.Team) || !validAuthorityString(r.Namespace) {
		return ErrForbidden
	}
	for _, value := range append([]string{r.Environment, r.Module, p.Username}, p.Groups...) {
		if value != "" && !validAuthorityString(value) {
			return ErrForbidden
		}
	}
	if r.Action == Approve && !validAuthorityString(r.RequestedBy) {
		return ErrForbidden
	}
	for _, b := range bindings {
		if !contains(p.Groups, b.Group, false) || !contains(b.Teams, r.Team, true) || !contains(b.Namespaces, r.Namespace, true) ||
			!matchesOptionalScope(b.Environments, r.Environment) || !matchesOptionalScope(b.Modules, r.Module) {
			continue
		}
		switch r.Action {
		case Read:
			return nil
		case Plan, Apply, Cancel:
			if b.Role == Operator || b.Role == Admin {
				return nil
			}
		case Approve:
			if b.Role == Admin || b.Role == Approver && (r.RequestedBy != p.Subject || r.AllowSelfApproval) {
				return nil
			}
		case Manage:
			if b.Role == Admin {
				return nil
			}
		}
	}
	return ErrForbidden
}

func matchesOptionalScope(scopes []string, value string) bool {
	return len(scopes) == 0 || value != "" && contains(scopes, value, true)
}

// BindingsDigest identifies validated authorization configuration. Binding and
// scope ordering, duplicate entries, and nil versus empty lists do not affect
// the digest. It does not include issuer or audience configuration.
func BindingsDigest(bindings []Binding) (string, error) {
	if err := ValidateBindings(bindings); err != nil {
		return "", err
	}
	records := make([]string, 0, len(bindings))
	for _, b := range bindings {
		canonical := Binding{
			Group: b.Group, Role: b.Role, Teams: canonicalScopes(b.Teams), Namespaces: canonicalScopes(b.Namespaces),
			Environments: canonicalScopes(b.Environments), Modules: canonicalScopes(b.Modules),
		}
		raw, err := json.Marshal(canonical)
		if err != nil {
			return "", err
		}
		records = append(records, string(raw))
	}
	sort.Strings(records)
	unique := make([]string, 0, len(records))
	for _, record := range records {
		if len(unique) == 0 || unique[len(unique)-1] != record {
			unique = append(unique, record)
		}
	}
	raw, err := json.Marshal(unique)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte("infrakube.access.bindings.v1\n"), raw...))
	return hex.EncodeToString(sum[:]), nil
}

func canonicalScopes(scopes []string) []string {
	values := append([]string{}, scopes...)
	sort.Strings(values)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if len(out) == 0 || out[len(out)-1] != value {
			out = append(out, value)
		}
	}
	return out
}
