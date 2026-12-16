package crypto

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"

	"github.com/emmansun/gmsm/sm3"
)

const sm3StreamBufSize = 64 * 1024

// NewSM3Hash returns a streaming hash.Hash implementing SM3.
func NewSM3Hash() hash.Hash {
	return sm3.New()
}

// SM3AndMD5Reader computes both SM3 and MD5 digests in a single streaming pass.
func SM3AndMD5Reader(r io.Reader) (sm3Hex string, md5Hex string, err error) {
	if r == nil {
		return "", "", errors.New("crypto: nil reader")
	}
	hSM3 := sm3.New()
	hMD5 := md5.New()
	buf := make([]byte, sm3StreamBufSize)
	if _, err := io.CopyBuffer(io.MultiWriter(hSM3, hMD5), r, buf); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(hSM3.Sum(nil)), hex.EncodeToString(hMD5.Sum(nil)), nil
}

// SM3Bytes computes the SM3 digest of data and returns its lowercase hex string.
func SM3Bytes(data []byte) string {
	sum := sm3.Sum(data)
	return hex.EncodeToString(sum[:])
}

// SM3Reader computes the SM3 digest by streaming from r and returns its lowercase hex string.
func SM3Reader(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("crypto: nil reader")
	}
	h := sm3.New()
	buf := make([]byte, sm3StreamBufSize)
	if _, err := io.CopyBuffer(h, r, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SM3File computes the SM3 digest of the file at path in a streaming manner.
func SM3File(path string) (string, error) {
	if path == "" {
		return "", errors.New("crypto: empty file path")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return SM3Reader(f)
}
