package gokhttp_download

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	gokhttp_requests "github.com/BRUHItsABunny/gOkHttp/requests"
	gokhttp_responses "github.com/BRUHItsABunny/gOkHttp/responses"
	"github.com/etherlabsio/go-m3u8/m3u8"
)

// EncryptionInfo describes how a single segment is encrypted, derived from the
// EXT-X-KEY tag that applies to it.
type EncryptionInfo struct {
	Method string // AES-128, SAMPLE-AES (NONE is represented by a nil *EncryptionInfo)
	KeyURI string // absolute URL of the key file
	IV     []byte // 16-byte initialization vector
}

// buildEncryptionInfo turns the currently-active KeyItem into an EncryptionInfo
// for the segment at the given media sequence number. It returns nil when there
// is no encryption (no key, or METHOD=NONE).
func buildEncryptionInfo(ki *m3u8.KeyItem, base *url.URL, msn int) *EncryptionInfo {
	if ki == nil || ki.Encryptable == nil {
		return nil
	}
	e := ki.Encryptable
	if e.Method == "" || strings.EqualFold(e.Method, "NONE") {
		return nil
	}

	info := &EncryptionInfo{Method: e.Method}
	if e.URI != nil {
		info.KeyURI = buildURLFromBase(base, *e.URI)
	}
	if e.IV != nil {
		if iv, err := parseHexIV(*e.IV); err == nil {
			info.IV = iv
		}
	}
	// Per RFC 8216 §5.2, when IV is absent for AES-128 the IV is the segment's
	// media sequence number as a 128-bit big-endian integer.
	if info.IV == nil {
		info.IV = defaultIV(msn)
	}
	return info
}

// parseHexIV parses an IV attribute value (e.g. "0x1234...") into 16 bytes.
func parseHexIV(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	iv, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("hex.DecodeString: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("IV must be %d bytes, got %d", aes.BlockSize, len(iv))
	}
	return iv, nil
}

// defaultIV builds the implicit IV from a media sequence number.
func defaultIV(msn int) []byte {
	iv := make([]byte, aes.BlockSize)
	binary.BigEndian.PutUint64(iv[8:], uint64(msn))
	return iv
}

// fetchKey downloads the AES key, caching it by URI so each key is fetched once.
func (st *StreamHLSTask) fetchKey(ctx context.Context, keyURI string) ([]byte, error) {
	if v, ok := st.keyCache.Get(keyURI); ok {
		return v, nil
	}
	req, err := gokhttp_requests.MakeGETRequest(ctx, keyURI, st.Opts...)
	if err != nil {
		return nil, fmt.Errorf("requests.MakeGETRequest: %w", err)
	}
	resp, err := st.HClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hClient.Do: %w", err)
	}
	data, err := gokhttp_responses.ResponseBytes(resp)
	if err != nil {
		return nil, fmt.Errorf("responses.ResponseBytes: %w", err)
	}
	st.keyCache.Set(keyURI, data)
	return data, nil
}

// decryptSegment decrypts a downloaded segment in place according to enc. When
// enc is nil the data is returned unchanged.
func (st *StreamHLSTask) decryptSegment(ctx context.Context, data []byte, enc *EncryptionInfo) ([]byte, error) {
	if enc == nil {
		return data, nil
	}

	switch {
	case strings.EqualFold(enc.Method, "AES-128"):
		if enc.KeyURI == "" {
			return nil, fmt.Errorf("AES-128 segment missing key URI")
		}
		key, err := st.fetchKey(ctx, enc.KeyURI)
		if err != nil {
			return nil, fmt.Errorf("fetchKey: %w", err)
		}
		if len(key) != 16 {
			return nil, fmt.Errorf("invalid AES-128 key length: %d", len(key))
		}
		return decryptAES128CBC(data, key, enc.IV)
	case strings.EqualFold(enc.Method, "SAMPLE-AES"):
		return nil, fmt.Errorf("SAMPLE-AES encryption is not supported")
	default:
		return nil, fmt.Errorf("unsupported encryption method: %s", enc.Method)
	}
}

// decryptAES128CBC decrypts AES-128-CBC encrypted segment data and removes the
// trailing PKCS#7 padding.
func decryptAES128CBC(data, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes.NewCipher: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("invalid IV length: %d", len(iv))
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext is not a multiple of the block size: %d", len(data))
	}

	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	return pkcs7Unpad(out)
}

// pkcs7Unpad removes PKCS#7 padding from decrypted data.
func pkcs7Unpad(data []byte) ([]byte, error) {
	n := len(data)
	if n == 0 {
		return nil, fmt.Errorf("empty plaintext")
	}
	pad := int(data[n-1])
	if pad == 0 || pad > aes.BlockSize || pad > n {
		return nil, fmt.Errorf("invalid PKCS#7 padding: %d", pad)
	}
	for _, b := range data[n-pad:] {
		if int(b) != pad {
			return nil, fmt.Errorf("invalid PKCS#7 padding bytes")
		}
	}
	return data[:n-pad], nil
}
