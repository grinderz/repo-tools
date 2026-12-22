//go:build !unix

package cli

import "os"

// Exclusive creation and the file identity check still apply.
const renovateLogFlags = 0

func validRenovateLogLinks(os.FileInfo) bool { return true }
