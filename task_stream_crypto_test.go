package gokhttp_download

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

func pkcs7Pad(data []byte) []byte {
	pad := aes.BlockSize - len(data)%aes.BlockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func TestDecryptAES128CBCRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := defaultIV(42)
	plaintext := []byte("the quick brown fox jumps over the lazy dog, encrypted via AES-128-CBC")

	padded := pkcs7Pad(plaintext)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	got, err := decryptAES128CBC(ciphertext, key, iv)
	if err != nil {
		t.Fatalf("decryptAES128CBC: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round-trip mismatch:\n got: %q\nwant: %q", got, plaintext)
	}
}

func TestParseHexIV(t *testing.T) {
	iv, err := parseHexIV("0x000102030405060708090A0B0C0D0E0F")
	if err != nil {
		t.Fatalf("parseHexIV: %v", err)
	}
	want := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	if !bytes.Equal(iv, want) {
		t.Fatalf("got %v want %v", iv, want)
	}

	if _, err := parseHexIV("0x1234"); err == nil {
		t.Fatal("expected error for short IV")
	}
}

func TestDefaultIV(t *testing.T) {
	iv := defaultIV(1)
	want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	if !bytes.Equal(iv, want) {
		t.Fatalf("got %v want %v", iv, want)
	}
}
