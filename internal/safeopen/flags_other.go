//go:build !unix

package safeopen

import (
	"os"
	"strings"
)

const readFlags = os.O_RDONLY

func isRefusal(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}
