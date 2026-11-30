//go:build windows

package hub

import (
	"errors"
	"strings"
)

type hubBstoreProvider = any

func (n *Node) mountOptionalBstoreProvider(getenv func(string) string) error {
	if strings.TrimSpace(getenv("NEKTAR_BSTORE_PROVIDER")) == "1" {
		return errors.New("bstore provider requires Linux/macOS (upstream lightwebinc/bstore uses POSIX flock)")
	}
	return nil
}
