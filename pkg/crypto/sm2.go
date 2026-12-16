package crypto

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/emmansun/gmsm/sm2"
	"github.com/emmansun/gmsm/smx509"
)

// GenerateSM2KeyPair generates a new SM2 private/public key pair using crypto/rand.
func GenerateSM2KeyPair() (*sm2.PrivateKey, error) {
	return sm2.GenerateKey(rand.Reader)
}

// MarshalSM2PrivateKeyHex serializes an SM2 private scalar D as a 64-character lowercase hex string.
func MarshalSM2PrivateKeyHex(priv *sm2.PrivateKey) (string, error) {
	if priv == nil || priv.D == nil {
		return "", errors.New("crypto: nil SM2 private key")
	}
	var raw [32]byte
	priv.D.FillBytes(raw[:])
	return hex.EncodeToString(raw[:]), nil
}

// ParseSM2PrivateKeyHex parses a 32-byte hex-encoded SM2 private key (optional 0x prefix allowed).
func ParseSM2PrivateKeyHex(hexStr string) (*sm2.PrivateKey, error) {
	clean := strings.TrimSpace(hexStr)
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "0x"), "0X")
	if clean == "" {
		return nil, errors.New("crypto: empty SM2 private key hex")
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("crypto: invalid SM2 private key hex: %w", err)
	}
	return sm2.NewPrivateKey(raw)
}

// MarshalSM2PublicKeyHex serializes an SM2 public key in uncompressed 65-byte format (0x04 || X || Y)
// encoded as a 130-character lowercase hex string.
func MarshalSM2PublicKeyHex(pub *ecdsa.PublicKey) (string, error) {
	if pub == nil || pub.X == nil || pub.Y == nil {
		return "", errors.New("crypto: nil SM2 public key")
	}
	var raw [65]byte
	raw[0] = 0x04
	pub.X.FillBytes(raw[1:33])
	pub.Y.FillBytes(raw[33:65])
	// Validate point lies on SM2 curve before returning.
	if _, err := sm2.NewPublicKey(raw[:]); err != nil {
		return "", fmt.Errorf("crypto: invalid SM2 public key: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ParseSM2PublicKeyHex parses a hex-encoded SM2 public key.
// Accepts both 65-byte uncompressed (04||X||Y) and 64-byte raw (X||Y) encodings.
func ParseSM2PublicKeyHex(hexStr string) (*ecdsa.PublicKey, error) {
	clean := strings.TrimSpace(hexStr)
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "0x"), "0X")
	if clean == "" {
		return nil, errors.New("crypto: empty SM2 public key hex")
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("crypto: invalid SM2 public key hex: %w", err)
	}
	if len(raw) == 64 {
		uncompressed := make([]byte, 65)
		uncompressed[0] = 0x04
		copy(uncompressed[1:], raw)
		raw = uncompressed
	}
	return sm2.NewPublicKey(raw)
}

// MarshalSM2PrivateKeyPEM encodes an SM2 private key into PKCS#8 PEM format.
func MarshalSM2PrivateKeyPEM(priv *sm2.PrivateKey) ([]byte, error) {
	if priv == nil {
		return nil, errors.New("crypto: nil SM2 private key")
	}
	der, err := smx509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("crypto: marshal SM2 private key PKCS8: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	}), nil
}

// ParseSM2PrivateKeyPEM parses a PEM-encoded SM2 private key (PKCS#8, SM2, or EC format).
func ParseSM2PrivateKeyPEM(pemBytes []byte) (*sm2.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("crypto: invalid PEM block for SM2 private key")
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := smx509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		if sm2Priv, ok := key.(*sm2.PrivateKey); ok {
			return sm2Priv, nil
		}
		if ecPriv, ok := key.(*ecdsa.PrivateKey); ok {
			return new(sm2.PrivateKey).FromECPrivateKey(ecPriv)
		}
		return nil, fmt.Errorf("crypto: unexpected private key type %T", key)
	case "SM2 PRIVATE KEY":
		return smx509.ParseSM2PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		ecPriv, err := smx509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		return new(sm2.PrivateKey).FromECPrivateKey(ecPriv)
	default:
		return nil, fmt.Errorf("crypto: unsupported PEM private key type %q", block.Type)
	}
}

// MarshalSM2PublicKeyPEM encodes an SM2 public key into PKIX SubjectPublicKeyInfo PEM format.
func MarshalSM2PublicKeyPEM(pub *ecdsa.PublicKey) ([]byte, error) {
	if pub == nil {
		return nil, errors.New("crypto: nil SM2 public key")
	}
	der, err := smx509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("crypto: marshal SM2 public key PKIX: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: der,
	}), nil
}

// ParseSM2PublicKeyPEM parses a PKIX PEM-encoded SM2 public key.
func ParseSM2PublicKeyPEM(pemBytes []byte) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("crypto: invalid PEM block for SM2 public key")
	}
	pubAny, err := smx509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := pubAny.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("crypto: unexpected public key type %T", pubAny)
	}
	if !sm2.IsSM2PublicKey(pub) {
		return nil, errors.New("crypto: public key is not on SM2 curve")
	}
	return pub, nil
}

// SignBatch signs a batch/manifest payload using SM2 (GB/T 32918.2-2016 with SM3 and default UID).
// The returned signature is ASN.1 DER encoded.
func SignBatch(priv *sm2.PrivateKey, data []byte) ([]byte, error) {
	if priv == nil {
		return nil, errors.New("crypto: nil SM2 private key")
	}
	return priv.Sign(rand.Reader, data, sm2.DefaultSM2SignerOpts)
}

// VerifyBatch verifies an ASN.1 DER SM2 signature over data produced by SignBatch.
func VerifyBatch(pub *ecdsa.PublicKey, data, sig []byte) bool {
	if pub == nil || len(sig) == 0 {
		return false
	}
	return sm2.VerifyASN1WithSM2(pub, nil, data, sig)
}
