package vault

import (
	"strings"
	"testing"
)

func TestCipherV2AADBindingAndV1BackwardCompat(t *testing.T) {
	c := NewStrictCipher("test-master-secret-32bytes-minimum!")

	// v2 ciphertext binds AAD cleanly.
	aad := "ssh_secret:acc_123"
	ct, err := c.EncryptStringWithAAD(`{"password":"secret-value"}`, aad)
	if err != nil {
		t.Fatalf("EncryptStringWithAAD failed: %v", err)
	}
	if !strings.HasPrefix(ct, "v2:") {
		t.Fatalf("expected v2: prefix, got %q", ct)
	}

	got, err := c.DecryptStringWithAAD(ct, aad)
	if err != nil {
		t.Fatalf("DecryptStringWithAAD with matching AAD failed: %v", err)
	}
	if got != `{"password":"secret-value"}` {
		t.Fatalf("decrypted mismatch: got %q", got)
	}

	// Swapping ciphertext to another account ID / context MUST fail authentication.
	if _, err := c.DecryptStringWithAAD(ct, "ssh_secret:acc_999"); err == nil {
		t.Fatal("expected decryption failure when AAD does not match")
	}
	if _, err := c.DecryptStringWithAAD(ct, ""); err == nil {
		t.Fatal("expected decryption failure when AAD is omitted for v2 ciphertext")
	}

	// Legacy v1 ciphertext remains transparently readable via DecryptStringWithAAD.
	v1ct, err := c.EncryptString("legacy-token-value")
	if err != nil {
		t.Fatalf("EncryptString v1 failed: %v", err)
	}
	if !strings.HasPrefix(v1ct, "v1:") {
		t.Fatalf("expected v1: prefix, got %q", v1ct)
	}
	gotLegacy, err := c.DecryptStringWithAAD(v1ct, aad)
	if err != nil {
		t.Fatalf("DecryptStringWithAAD should read legacy v1 ciphertext: %v", err)
	}
	if gotLegacy != "legacy-token-value" {
		t.Fatalf("legacy plaintext mismatch: got %q", gotLegacy)
	}
}
