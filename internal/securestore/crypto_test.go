package securestore

import (
	"bytes"
	"errors"
	"testing"
)

func TestCiphertextRoundTripAndNonce(t *testing.T) {
	key := bytes.Repeat([]byte{0x27}, keySize)
	path, account := "/data/account/job.bin", "account-123/job-456"
	for _, n := range []int{1, 42, MaxPlaintext} {
		data := bytes.Repeat([]byte{0xA5}, n)
		first, err := seal(key, path, account, data)
		if err != nil {
			t.Fatal(err)
		}
		second, err := seal(key, path, account, data)
		if err != nil {
			t.Fatal(err)
		}
		if len(first) != len(magic)+nonceSize+n+tagSize ||
			bytes.Equal(first[len(magic):len(magic)+nonceSize], second[len(magic):len(magic)+nonceSize]) {
			t.Fatal("invalid envelope or nonce reuse")
		}
		got, err := unseal(key, path, account, first)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("round trip: %v", err)
		}
		clear(got)
	}
}

func TestCiphertextRejectsTamperingWrongKeyPathAndAccount(t *testing.T) {
	key := bytes.Repeat([]byte{0x31}, keySize)
	path, account := "/data/account/token.bin", "account-1"
	record, err := seal(key, path, account, []byte("synthetic-credential"))
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int{0, len(magic), len(magic) + nonceSize, len(record) - 1} {
		tampered := bytes.Clone(record)
		tampered[offset] ^= 1
		if got, err := unseal(key, path, account, tampered); got != nil || !errors.Is(err, ErrIntegrity) {
			t.Fatalf("tamper at %d: %v", offset, err)
		}
	}
	for _, item := range []struct {
		key           []byte
		path, account string
	}{
		{bytes.Repeat([]byte{0x32}, keySize), path, account},
		{key, path + ".moved", account},
		{key, path, "account-2"},
	} {
		if got, err := unseal(item.key, item.path, item.account, record); got != nil || !errors.Is(err, ErrIntegrity) {
			t.Fatal("binding or key mismatch accepted")
		}
	}
	if bytes.Equal(associatedData("/a", "bc"), associatedData("/ab", "c")) {
		t.Fatal("ambiguous associated data")
	}
}

func TestCiphertextBounds(t *testing.T) {
	key := make([]byte, keySize)
	for _, size := range []int{0, MaxPlaintext + 1} {
		if _, err := seal(key, "/data/a", "a", make([]byte, size)); !errors.Is(err, ErrSize) {
			t.Fatalf("size %d: %v", size, err)
		}
	}
	for _, size := range []int{0, minCiphertext - 1, maxCiphertext + 1} {
		if _, err := unseal(key, "/data/a", "a", make([]byte, size)); !errors.Is(err, ErrIntegrity) {
			t.Fatalf("record size %d: %v", size, err)
		}
	}
	if _, err := seal(make([]byte, keySize-1), "/data/a", "a", []byte("data")); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatal("short key accepted")
	}
}
