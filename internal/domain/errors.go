package domain

import "errors"

// ErrLockConflict reports that a conditional write found the row at a newer
// lock_version than the caller expected (the optimistic-locking race behind
// the API's ETag/If-Match). Services return it instead of sql.ErrNoRows when
// a lock-checked UPDATE/DELETE affects no row, so HTTP layers can answer 409
// rather than 404 or 500.
var ErrLockConflict = errors.New("record changed since it was fetched")

// LockVersionCheck translates an optional If-Match lock version into the SQL
// sentinel: -1 disables the conditional WHERE clause.
func LockVersionCheck(ifMatchVersion *int64) int64 {
	if ifMatchVersion == nil {
		return -1
	}
	return *ifMatchVersion
}
