//go:build !linux && !darwin

package fetcher

import "os"

// Without cross-process exclusion use the archive only.
func lockRedditKey(*os.File) bool { return false }
