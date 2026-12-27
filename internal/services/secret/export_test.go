package secret

import "time"

// RetryEvery makes r begin a pass that met an error again after d.
func (r *Replacement) RetryEvery(d time.Duration) { r.retry = d }
