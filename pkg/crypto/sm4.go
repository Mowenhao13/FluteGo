package crypto

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/emmansun/gmsm/sm3"
	"github.com/emmansun/gmsm/sm4"
)

// SM4KeySize is the 128-bit key size in bytes required by SM4.
const SM4KeySize = sm4.BlockSize // 16 bytes

// DeriveSymbolIV derives a deterministic 16-byte IV/nonce from (toi, chunkIdx, symbolID)
// encoded in big-endian order using SM3: SM3(toi || chunkIdx || symbolID)[:16].
// Because each (toi, chunkIdx, symbolID) tuple produces a distinct counter block,
// symbol encryption/decryption is orthogonal to packet arrival order and packet loss.
func DeriveSymbolIV(toi, chunkIdx, symbolID uint32) [sm4.BlockSize]byte {
	var input [12]byte
	binary.BigEndian.PutUint32(input[0:4], toi)
	binary.BigEndian.PutUint32(input[4:8], chunkIdx)
	binary.BigEndian.PutUint32(input[8:12], symbolID)

	digest := sm3.Sum(input[:])
	var iv [sm4.BlockSize]byte
	copy(iv[:], digest[:sm4.BlockSize])
	return iv
}

// SymbolCipher caches an expanded SM4 cipher.Block so high-throughput callers
// can encrypt or decrypt many symbols without repeating key-schedule allocation.
// SymbolCipher is safe for concurrent use by multiple goroutines because
// cipher.NewCTR creates lightweight per-call stream state without mutating block.
type SymbolCipher struct {
	block cipher.Block
}

// NewSymbolCipher constructs a reusable SymbolCipher from a 16-byte SM4 key.
func NewSymbolCipher(key []byte) (*SymbolCipher, error) {
	if len(key) != SM4KeySize {
		return nil, fmt.Errorf("crypto: invalid SM4 key length %d (expected %d)", len(key), SM4KeySize)
	}
	block, err := sm4.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return &SymbolCipher{block: block}, nil
}

// NewSymbolCipherHex constructs a reusable SymbolCipher from a hex-encoded 16-byte SM4 key.
func NewSymbolCipherHex(keyHex string) (*SymbolCipher, error) {
	key, err := ParseSM4KeyHex(keyHex)
	if err != nil {
		return nil, err
	}
	return NewSymbolCipher(key)
}

// CryptSymbol encrypts or decrypts src into dst for the given (toi, chunkIdx, symbolID)
// using SM4-CTR. len(dst) must equal len(src); encryption and decryption are identical
// XOR operations. dst and src may overlap completely (in-place) or be disjoint.
func (c *SymbolCipher) CryptSymbol(toi, chunkIdx, symbolID uint32, dst, src []byte) error {
	if c == nil || c.block == nil {
		return errors.New("crypto: uninitialized SymbolCipher")
	}
	if len(dst) != len(src) {
		return fmt.Errorf("crypto: dst length (%d) must equal src length (%d)", len(dst), len(src))
	}
	if len(src) == 0 {
		return nil
	}
	iv := DeriveSymbolIV(toi, chunkIdx, symbolID)
	stream := cipher.NewCTR(c.block, iv[:])
	stream.XORKeyStream(dst, src)
	return nil
}

// CryptSymbol performs one-shot per-symbol SM4-CTR encryption or decryption.
// For high-throughput loops, prefer NewSymbolCipher to reuse the key schedule.
func CryptSymbol(key []byte, toi, chunkIdx, symbolID uint32, dst, src []byte) error {
	c, err := NewSymbolCipher(key)
	if err != nil {
		return err
	}
	return c.CryptSymbol(toi, chunkIdx, symbolID, dst, src)
}

// GenerateSM4Key generates a cryptographically random 16-byte SM4 key.
func GenerateSM4Key() ([]byte, error) {
	key := make([]byte, SM4KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	return key, nil
}

// GenerateSM4KeyHex generates a random 16-byte SM4 key encoded as 32 hex characters.
func GenerateSM4KeyHex() (string, error) {
	key, err := GenerateSM4Key()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// ParseSM4KeyHex decodes a hex-encoded 16-byte SM4 key (optional 0x prefix allowed).
func ParseSM4KeyHex(keyHex string) ([]byte, error) {
	clean := strings.TrimSpace(keyHex)
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "0x"), "0X")
	if clean == "" {
		return nil, errors.New("crypto: empty SM4 key hex")
	}
	key, err := hex.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("crypto: invalid SM4 key hex: %w", err)
	}
	if len(key) != SM4KeySize {
		return nil, fmt.Errorf("crypto: invalid SM4 key length %d bytes (expected %d)", len(key), SM4KeySize)
	}
	return key, nil
}
