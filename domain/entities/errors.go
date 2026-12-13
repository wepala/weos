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
