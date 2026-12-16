package crypto

import (
	"errors"
	"fmt"
)

// SecurityConfig holds national-standard (GM/T) cryptographic settings for FluteGo.
type SecurityConfig struct {
	EncryptEnabled   bool   `json:"encryptEnabled"`
	SignEnabled      bool   `json:"signEnabled"`
	SM4KeyHex        string `json:"sm4KeyHex"`
	SM2PrivateKeyHex string `json:"sm2PrivateKeyHex"`
	SM2PublicKeyHex  string `json:"sm2PublicKeyHex"`
}

// Validate checks that enabled security modes have syntactically valid keys.
func (c SecurityConfig) Validate() error {
	if c.EncryptEnabled {
		if _, err := ParseSM4KeyHex(c.SM4KeyHex); err != nil {
			return fmt.Errorf("invalid security config (encryptEnabled): %w", err)
		}
	}
	if c.SignEnabled {
		if c.SM2PrivateKeyHex == "" && c.SM2PublicKeyHex == "" {
			return errors.New("invalid security config (signEnabled): at least one of sm2PrivateKeyHex or sm2PublicKeyHex is required")
		}
		if c.SM2PrivateKeyHex != "" {
			if _, err := ParseSM2PrivateKeyHex(c.SM2PrivateKeyHex); err != nil {
				return fmt.Errorf("invalid security config (sm2PrivateKeyHex): %w", err)
			}
		}
		if c.SM2PublicKeyHex != "" {
			if _, err := ParseSM2PublicKeyHex(c.SM2PublicKeyHex); err != nil {
				return fmt.Errorf("invalid security config (sm2PublicKeyHex): %w", err)
			}
		}
	}
	return nil
}
