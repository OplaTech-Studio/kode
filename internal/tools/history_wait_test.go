package tools

import "time"

// WaitForHistory gives git longer to say which files it has than the user is made to wait: on a busy
// machine kode asked instead, as it should.
func (r *Registry) WaitForHistory(most time.Duration) { r.fsState.historyWait = most }
