//go:build !windows

package vault

func restrictSecretFileACL(_ string) error {
	return nil
}
