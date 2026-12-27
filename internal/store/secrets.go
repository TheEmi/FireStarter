package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Secret values (App.Runtime.Secrets) are stored sealed with AES-256-GCM under
// a key in <data>/secret.key, created on first use. The database alone (a
// copy or a backup) does not reveal them; the key file is needed as well.

const sealPrefix = "enc:v1:"

type keyring struct {
	once sync.Once
	path string
	aead cipher.AEAD
	err  error
}

func (k *keyring) get() (cipher.AEAD, error) {
	k.once.Do(func() {
		key, err := os.ReadFile(k.path)
		if errors.Is(err, os.ErrNotExist) {
			key = make([]byte, 32)
			if _, err = rand.Read(key); err != nil {
				k.err = err
				return
			}
			// O_EXCL: never replace a key another process just created.
			f, ferr := os.OpenFile(k.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if ferr == nil {
				_, ferr = f.Write(key)
				if cerr := f.Close(); ferr == nil {
					ferr = cerr
				}
			}
			if ferr != nil {
				if !errors.Is(ferr, os.ErrExist) {
					k.err = fmt.Errorf("create %s: %w", k.path, ferr)
					return
				}
				key, err = os.ReadFile(k.path)
			}
		}
		if err != nil {
			k.err = fmt.Errorf("read %s: %w", k.path, err)
			return
		}
		if len(key) != 32 {
			k.err = fmt.Errorf("%s must hold 32 bytes, has %d", k.path, len(key))
			return
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			k.err = err
			return
		}
		k.aead, k.err = cipher.NewGCM(block)
	})
	return k.aead, k.err
}

func newKeyring(dbPath string) *keyring {
	return &keyring{path: filepath.Join(filepath.Dir(dbPath), "secret.key")}
}

// Sealed reports whether v is a value produced by Seal.
func Sealed(v string) bool { return strings.HasPrefix(v, sealPrefix) }

// Seal encrypts a secret value for storage.
func (s *Store) Seal(plain string) (string, error) {
	aead, err := s.keys.get()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := aead.Seal(nonce, nonce, []byte(plain), []byte(sealPrefix))
	return sealPrefix + base64.RawStdEncoding.EncodeToString(ct), nil
}

// Unseal decrypts a value produced by Seal. Values without the prefix are
// returned as they are (written before they were sealed).
func (s *Store) Unseal(v string) (string, error) {
	if !Sealed(v) {
		return v, nil
	}
	aead, err := s.keys.get()
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(v, sealPrefix))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("corrupt secret value")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(sealPrefix))
	if err != nil {
		return "", errors.New("secret value cannot be decrypted (was secret.key replaced?)")
	}
	return string(plain), nil
}

// AppEnv returns the app's environment with its secrets decrypted; secrets
// win over plain variables of the same name.
func (s *Store) AppEnv(a App) (map[string]string, error) {
	env := make(map[string]string, len(a.Runtime.Env)+len(a.Runtime.Secrets))
	for k, v := range a.Runtime.Env {
		env[k] = v
	}
	for k, v := range a.Runtime.Secrets {
		plain, err := s.Unseal(v)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", k, err)
		}
		env[k] = plain
	}
	return env, nil
}
