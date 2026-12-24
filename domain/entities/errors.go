package entities

import "errors"

var ErrAccessDenied = errors.New("access denied")

// ErrNoAccount refuses a write that names no account on an instance whose
// accounts are fenced (ACCOUNT_MODE=shared, or ACCOUNT_MODE=single once the
// instance holds more than one account). A record stored with no account is one
// the account fence cannot place, so the write fails rather than landing where
// no account can see it.
var ErrNoAccount = errors.New("the write names no account")

// ErrGranteeOutsideAccount refuses a permission grant whose grantee is not a
// member of the record's account, once the account fence is armed (wm-mki1xt).
// The fence is absolute: a grant never carries a read across it, so such a
// grant would give its holder nothing.
var ErrGranteeOutsideAccount = errors.New("the grantee is not a member of the record's account, " +
	"so the grant would give them nothing")

// ErrNotAccountMember refuses a read that names an account its caller is not
// a member of, once accounts are fenced: the caller asked for another
// account's records by name, and the fence would otherwise answer with an
// empty list that does not say why.
var ErrNotAccountMember = errors.New("the caller is not a member of that account")

// ErrAccountNotWorkedIn refuses a read that names an account its caller is a
// member of but is not working in, once accounts are fenced: the fence reads
// the account the caller works in, so the named account's records are reached
// by working in it, not by naming it.
var ErrAccountNotWorkedIn = errors.New("the caller is not working in that account")

// ErrAccountFilterUnchecked answers a listing whose named account could not
// be checked against its caller's memberships: the read of the membership
// failed. Its text is all a caller is told; the read's own error, which names
// the agent and the driver, is logged.
var ErrAccountFilterUnchecked = errors.New("the account this listing names could not be checked")

// ErrAccessUnchecked answers a read, a change or a delete of a record whose
// caller's right to it could not be checked: the lookup of the caller's role
// or of their grant failed. It is neither a refusal (ErrAccessDenied) nor
// "not found": the caller may well hold the right. Its text is all a caller is
// told. Whoever returns it has logged the lookup's own error, which names the
// agent, the account and the driver, so a route answers a generic 500.
var ErrAccessUnchecked = errors.New("the caller's access to this record could not be checked")

// AccountFilterRefusal refuses a listing whose filter names an account other
// than the one its caller answers for. Kind is ErrNotAccountMember or
// ErrAccountNotWorkedIn, and errors.Is matches it. Named is the account the
// listing named and WorkingIn the account its caller works in, so a client
// can act on the refusal without reading the sentence; Reason is the sentence
// a person reads.
type AccountFilterRefusal struct {
	Kind      error
	Named     string
	WorkingIn string
	Reason    string
}

func (e *AccountFilterRefusal) Error() string {
	if e.Kind == nil {
		return e.Reason
	}
	return e.Kind.Error() + ": " + e.Reason
}

func (e *AccountFilterRefusal) Unwrap() error { return e.Kind }
