package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"github.com/huali/m2od/internal/config"
)

// LoadOrCreateLocalKey loads the unified 0600 loopback API key, creating a new
// 256-bit random hex key only when the file does not exist.
func LoadOrCreateLocalKey(path string) (string, error) {
	raw, err := config.ReadPrivateFile(path, 256)
	if err == nil {
		k := strings.TrimSpace(string(raw))
		if len(k) < 32 {
			return "", errors.New("local key too short")
		}
		return k, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	k := hex.EncodeToString(buf[:])
	if err := config.WritePrivateFile(path, []byte(k+"\n")); err != nil {
		return "", err
	}
	return k, nil
}

// MatchLocalKey compares provided and expected keys in constant time.
func MatchLocalKey(provided, expected string) bool {
	if provided == "" || expected == "" || len(provided) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}
