package mail

import "context"

// DomainRecord is a provider's DNS instruction. Names may be relative,
// TTL may be nonnumeric, and nil Priority means no priority was supplied.
type DomainRecord struct {
	Record, Type, Name, Value, Status, TTL string
	Priority                               *int
}

// SendingDomain describes a provider's domain and verification records.
// Status values are provider-specific, not proof of tenant ownership.
type SendingDomain struct {
	ID, Name, Status string
	Records          []DomainRecord
}

// DomainManager manages sending domains by name on creation and provider
// ID thereafter. Callers must authorize the domain and ID for their tenant.
// VerifyDomain starts verification; use GetDomain to check the result.
type DomainManager interface {
	CreateDomain(context.Context, string) (SendingDomain, error)
	GetDomain(context.Context, string) (SendingDomain, error)
	VerifyDomain(context.Context, string) error
	DeleteDomain(context.Context, string) error
}
