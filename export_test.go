package warp

import "time"

// SetGrepTime replaces how long a Grep lets git search, until the
// returned function is called.
func SetGrepTime(d time.Duration) func() {
	old := grepTime
	grepTime = d
	return func() { grepTime = old }
}
