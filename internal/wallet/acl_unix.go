//go:build !windows

package wallet

import "github.com/kryptokrates/nektar/internal/core"

func hardenFileACL(path string) error {
	return core.HardenSecretFileACL(path)
}
