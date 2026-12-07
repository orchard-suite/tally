package ledger

import (
	"errors"
	"strings"
)

// The kinds of scope a question may name.
const (
	ScopeAccount  = "account"
	ScopeGroup    = "group"
	ScopeResource = "resource"
	ScopeEntity   = "entity"
	ScopeProgram  = "program"
)

// Scope is what a question is about: an account, a group, or a resource
// by the provider's id; a catalog entity by blueprint:key; or a program,
// program:<key>, which is every catalog entity that names it.
type Scope struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// ParseScope reads a scope. A provider id is told apart by its shape: an
// id with no path past the account is the account, one that ends at a
// group is the group, and anything deeper is a resource. Provider ids are
// compared in lower case.
func ParseScope(s string) (Scope, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Scope{}, errors.New("scope is required: an account, group, or resource id, a catalog entity (blueprint:key), or program:<key>")
	}
	if !strings.HasPrefix(s, "/") {
		blueprint, k, ok := strings.Cut(s, ":")
		if !ok || blueprint == "" || k == "" {
			return Scope{}, errors.New("scope: want a provider id that starts with /, blueprint:key, or program:<key>")
		}
		if blueprint == ScopeProgram {
			return Scope{Kind: ScopeProgram, ID: k}, nil
		}
		return Scope{Kind: ScopeEntity, ID: s}, nil
	}
	id := strings.TrimSuffix(strings.ToLower(s), "/")
	return Scope{Kind: IDKind(id), ID: id}, nil
}

// IDKind says whether a provider id is an account, a group, or a
// resource, by its path: /<accounts>/<id> is an account, and
// /<accounts>/<id>/<groups>/<id> a group.
func IDKind(id string) string {
	parts := strings.Split(strings.Trim(id, "/"), "/")
	switch len(parts) {
	case 2:
		return ScopeAccount
	case 4:
		return ScopeGroup
	default:
		return ScopeResource
	}
}

func (s Scope) String() string {
	if s.Kind == ScopeProgram {
		return ScopeProgram + ":" + s.ID
	}
	return s.ID
}

// Within is the provider ids a scope covers, once its catalog entities
// are resolved: a row is in the scope when its account, group, or
// resource is one of them.
type Within []string
