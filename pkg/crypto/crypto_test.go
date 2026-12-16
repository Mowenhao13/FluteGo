package crypto

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSM3Vectors(t *testing.T) {
	// GB/T 32905-2016 standard test vectors
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{
			name: "empty",
			in:   []byte(""),
			want: "1ab21d8355cfa17f8e61194831e81a8f22bec8c728fefb747ed035eb5082aa2b",
		},
		{
			name: "abc",
			in:   []byte("abc"),
			want: "66c7f0f462eeedd9d1f2d46bdc10e4e24167c4875cf2f7a2297da02b8f4ba8e0",
		},
		{
			name: "64-byte abcd*16",
			in:   bytes.Repeat([]byte("abcd"), 16),
			want: "debe9ff92275b8a138604889c18e5a4d6fdb70e5387e5765293dcba39c0c5732",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SM3Bytes(tc.in); got != tc.want {
				t.Fatalf("SM3Bytes mismatch: got %s, want %s", got, tc.want)
			}
			gotReader, err := SM3Reader(bytes.NewReader(tc.in))
			if err != nil {
				t.Fatalf("SM3Reader error: %v", err)
			}
			if gotReader != tc.want {
				t.Fatalf("SM3Reader mismatch: got %s, want %s", gotReader, tc.want)
			}
		})
	}
}

func TestSM3FileAndStreaming(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.bin")
	payload := bytes.Repeat([]byte("FluteGo-SM3-Streaming-Test-0123456789!"), 5000)
	if err := os.WriteFile(path, payload, 0644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	want := SM3Bytes(payload)
	got, err := SM3File(path)
	if err != nil {
		t.Fatalf("SM3File error: %v", err)
	}
	if got != want {
		t.Fatalf("SM3File mismatch: got %s, want %s", got, want)
	}

	if _, err := SM3File(filepath.Join(dir, "missing.bin")); err == nil {
		t.Fatal("expected error for missing file")
	}
	if _, err := SM3Reader(nil); err == nil {
		t.Fatal("expected error for nil reader")
	}
}

func TestSM4CTRSymbolRoundtripAndOrthogonality(t *testing.T) {
	key, err := GenerateSM4Key()
	if err != nil {
		t.Fatalf("GenerateSM4Key: %v", err)
	}
	cipherHelper, err := NewSymbolCipher(key)
	if err != nil {
		t.Fatalf("NewSymbolCipher: %v", err)
	}

	lengths := []int{0, 1, 15, 16, 17, 1024, 1384, 1408}
	for _, n := range lengths {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*31 + 7)
		}

		// One-shot CryptSymbol
		enc := make([]byte, n)
		if err := CryptSymbol(key, 42, 3, 19, enc, src); err != nil {
			t.Fatalf("CryptSymbol encrypt len=%d: %v", n, err)
		}
		if len(enc) != len(src) {
			t.Fatalf("length not preserved: got %d, want %d", len(enc), len(src))
		}
		if n > 0 && bytes.Equal(enc, src) {
			t.Fatalf("ciphertext identical to plaintext for len=%d", n)
		}

		// Reusable SymbolCipher decryption (and symmetric XOR check)
		dec := make([]byte, n)
		if err := cipherHelper.CryptSymbol(42, 3, 19, dec, enc); err != nil {
			t.Fatalf("SymbolCipher decrypt len=%d: %v", n, err)
		}
		if !bytes.Equal(dec, src) {
			t.Fatalf("roundtrip mismatch for len=%d", n)
		}

		// In-place roundtrip
		inPlace := append([]byte(nil), src...)
		if err := cipherHelper.CryptSymbol(42, 3, 19, inPlace, inPlace); err != nil {
			t.Fatalf("in-place encrypt len=%d: %v", n, err)
		}
		if !bytes.Equal(inPlace, enc) {
			t.Fatalf("in-place ciphertext mismatch len=%d", n)
		}
		if err := cipherHelper.CryptSymbol(42, 3, 19, inPlace, inPlace); err != nil {
			t.Fatalf("in-place decrypt len=%d: %v", n, err)
		}
		if !bytes.Equal(inPlace, src) {
			t.Fatalf("in-place decrypt mismatch len=%d", n)
		}
	}

	// Wrong key mismatch
	wrongKey, err := GenerateSM4Key()
	if err != nil {
		t.Fatalf("GenerateSM4Key wrongKey: %v", err)
	}
	plain := bytes.Repeat([]byte("classified-payload-"), 64)
	ct := make([]byte, len(plain))
	if err := CryptSymbol(key, 1, 2, 3, ct, plain); err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	wrongDec := make([]byte, len(plain))
	if err := CryptSymbol(wrongKey, 1, 2, 3, wrongDec, ct); err != nil {
		t.Fatalf("wrong-key decrypt: %v", err)
	}
	if bytes.Equal(wrongDec, plain) {
		t.Fatal("wrong key unexpectedly recovered plaintext")
	}

	// Orthogonality: changing any of (toi, chunkIdx, symbolID) changes ciphertext
	ctDiffTOI := make([]byte, len(plain))
	ctDiffChunk := make([]byte, len(plain))
	ctDiffSym := make([]byte, len(plain))
	_ = cipherHelper.CryptSymbol(2, 2, 3, ctDiffTOI, plain)
	_ = cipherHelper.CryptSymbol(1, 3, 3, ctDiffChunk, plain)
	_ = cipherHelper.CryptSymbol(1, 2, 4, ctDiffSym, plain)
	if bytes.Equal(ct, ctDiffTOI) || bytes.Equal(ct, ctDiffChunk) || bytes.Equal(ct, ctDiffSym) {
		t.Fatal("IV reuse detected across distinct (toi, chunkIdx, symbolID)")
	}

	// Error cases
	if err := CryptSymbol([]byte("short"), 1, 1, 1, ct, plain); err == nil {
		t.Fatal("expected error for short key")
	}
	if err := cipherHelper.CryptSymbol(1, 1, 1, make([]byte, len(plain)-1), plain); err == nil {
		t.Fatal("expected error for mismatched dst/src lengths")
	}
}

func TestSM2KeysSignAndVerify(t *testing.T) {
	priv, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}

	// Hex serialization roundtrip
	privHex, err := MarshalSM2PrivateKeyHex(priv)
	if err != nil {
		t.Fatalf("MarshalSM2PrivateKeyHex: %v", err)
	}
	if len(privHex) != 64 {
		t.Fatalf("unexpected private key hex length: %d", len(privHex))
	}
	pubHex, err := MarshalSM2PublicKeyHex(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalSM2PublicKeyHex: %v", err)
	}
	if len(pubHex) != 130 || !strings.HasPrefix(pubHex, "04") {
		t.Fatalf("unexpected public key hex: %q", pubHex)
	}

	parsedPriv, err := ParseSM2PrivateKeyHex(privHex)
	if err != nil {
		t.Fatalf("ParseSM2PrivateKeyHex: %v", err)
	}
	parsedPub, err := ParseSM2PublicKeyHex(pubHex)
	if err != nil {
		t.Fatalf("ParseSM2PublicKeyHex: %v", err)
	}

	// PEM serialization roundtrip
	privPEM, err := MarshalSM2PrivateKeyPEM(priv)
	if err != nil {
		t.Fatalf("MarshalSM2PrivateKeyPEM: %v", err)
	}
	pubPEM, err := MarshalSM2PublicKeyPEM(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalSM2PublicKeyPEM: %v", err)
	}
	parsedPrivPEM, err := ParseSM2PrivateKeyPEM(privPEM)
	if err != nil {
		t.Fatalf("ParseSM2PrivateKeyPEM: %v", err)
	}
	parsedPubPEM, err := ParseSM2PublicKeyPEM(pubPEM)
	if err != nil {
		t.Fatalf("ParseSM2PublicKeyPEM: %v", err)
	}

	// Batch sign & verify across hex and PEM parsed keys
	manifest := []byte(`{"fdtId":1,"files":[{"toi":100,"name":"secret.tar","sm3":"abcd"}]}`)
	sig, err := SignBatch(parsedPriv, manifest)
	if err != nil {
		t.Fatalf("SignBatch: %v", err)
	}
	if !VerifyBatch(parsedPub, manifest, sig) {
		t.Fatal("VerifyBatch failed with hex parsed public key")
	}
	if !VerifyBatch(parsedPubPEM, manifest, sig) {
		t.Fatal("VerifyBatch failed with PEM parsed public key")
	}

	// Sign with PEM key, verify with original public key
	sig2, err := SignBatch(parsedPrivPEM, manifest)
	if err != nil {
		t.Fatalf("SignBatch PEM key: %v", err)
	}
	if !VerifyBatch(&priv.PublicKey, manifest, sig2) {
		t.Fatal("VerifyBatch failed for PEM signed payload")
	}

	// Tampered payload
	tampered := append([]byte(nil), manifest...)
	tampered[10] ^= 0x01
	if VerifyBatch(parsedPub, tampered, sig) {
		t.Fatal("VerifyBatch succeeded on tampered payload")
	}

	// Tampered signature
	badSig := append([]byte(nil), sig...)
	badSig[len(badSig)-1] ^= 0xFF
	if VerifyBatch(parsedPub, manifest, badSig) {
		t.Fatal("VerifyBatch succeeded on tampered signature")
	}

	// Wrong public key
	otherPriv, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair other: %v", err)
	}
	if VerifyBatch(&otherPriv.PublicKey, manifest, sig) {
		t.Fatal("VerifyBatch succeeded with wrong public key")
	}
}

func TestSecurityConfigValidationAndJSON(t *testing.T) {
	sm4Hex, err := GenerateSM4KeyHex()
	if err != nil {
		t.Fatalf("GenerateSM4KeyHex: %v", err)
	}
	priv, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	privHex, _ := MarshalSM2PrivateKeyHex(priv)
	pubHex, _ := MarshalSM2PublicKeyHex(&priv.PublicKey)

	cfg := SecurityConfig{
		EncryptEnabled:   true,
		SignEnabled:      true,
		SM4KeyHex:        sm4Hex,
		SM2PrivateKeyHex: privHex,
		SM2PublicKeyHex:  pubHex,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid SecurityConfig rejected: %v", err)
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded SecurityConfig
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded != cfg {
		t.Fatalf("SecurityConfig JSON roundtrip mismatch: got %+v, want %+v", decoded, cfg)
	}

	bad := SecurityConfig{EncryptEnabled: true, SM4KeyHex: "deadbeef"}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for invalid SM4KeyHex")
	}
	badSig := SecurityConfig{SignEnabled: true}
	if err := badSig.Validate(); err == nil {
		t.Fatal("expected error for SignEnabled with empty SM2 keys")
	}
}

func TestSymbolCipherConcurrent(t *testing.T) {
	key, err := GenerateSM4Key()
	if err != nil {
		t.Fatalf("GenerateSM4Key: %v", err)
	}
	sc, err := NewSymbolCipher(key)
	if err != nil {
		t.Fatalf("NewSymbolCipher: %v", err)
	}

	var wg sync.WaitGroup
	for g := uint32(0); g < 8; g++ {
		wg.Add(1)
		go func(worker uint32) {
			defer wg.Done()
			plain := bytes.Repeat([]byte{byte(worker + 1)}, 1384)
			ct := make([]byte, len(plain))
			pt := make([]byte, len(plain))
			for sym := uint32(0); sym < 50; sym++ {
				if err := sc.CryptSymbol(10, worker, sym, ct, plain); err != nil {
					t.Errorf("encrypt: %v", err)
					return
				}
				if err := sc.CryptSymbol(10, worker, sym, pt, ct); err != nil {
					t.Errorf("decrypt: %v", err)
					return
				}
				if !bytes.Equal(pt, plain) {
					t.Errorf("worker=%d sym=%d roundtrip mismatch", worker, sym)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
