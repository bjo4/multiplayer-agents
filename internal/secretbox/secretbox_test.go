package secretbox

import "testing"

func TestRoundTripAndContextBinding(t *testing.T) {
	box, err := Development()
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := box.Encrypt([]byte("provider-key"), "org-a:secret-a")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := box.Decrypt(encrypted, "org-a:secret-a")
	if err != nil || string(plain) != "provider-key" {
		t.Fatalf("round trip failed: %q %v", plain, err)
	}
	if _, err := box.Decrypt(encrypted, "org-b:secret-a"); err == nil {
		t.Fatal("ciphertext must not decrypt in another tenant context")
	}
}
