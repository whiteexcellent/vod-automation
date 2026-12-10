package securestore

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"io"
)

const (
	keySize       = 32
	nonceSize     = 12
	tagSize       = 16
	magic         = "VODSSTR1"
	maxCiphertext = len(magic) + nonceSize + tagSize + MaxPlaintext
	minCiphertext = len(magic) + nonceSize + tagSize + 1
)

// Length-prefix each component to make the binding unambiguous. Neither the
// account identity nor the path is stored alongside the encrypted record.
func associatedData(path, account string) []byte {
	aad := []byte("vod-automation/securestore/aes-256-gcm/v1\x00" + magic)
	for _, s := range []string{path, account} {
		aad = binary.BigEndian.AppendUint32(aad, uint32(len(s)))
		aad = append(aad, s...)
	}
	return aad
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, ErrKeyUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrKeyUnavailable
	}
	return cipher.NewGCM(block)
}

func seal(key []byte, path, account string, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > MaxPlaintext {
		return nil, ErrSize
	}
	gcm, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(magic)+nonceSize, len(magic)+nonceSize+len(data)+tagSize)
	copy(out, magic)
	nonce := out[len(magic):]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, ErrIO
	}
	return gcm.Seal(out, nonce, data, associatedData(path, account)), nil
}

func unseal(key []byte, path, account string, record []byte) ([]byte, error) {
	if len(record) < minCiphertext || len(record) > maxCiphertext ||
		!bytes.HasPrefix(record, []byte(magic)) {
		return nil, ErrIntegrity
	}
	gcm, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	n := len(magic) + nonceSize
	plain, err := gcm.Open(nil, record[len(magic):n], record[n:], associatedData(path, account))
	if err != nil {
		return nil, ErrIntegrity
	}
	return plain, nil
}
