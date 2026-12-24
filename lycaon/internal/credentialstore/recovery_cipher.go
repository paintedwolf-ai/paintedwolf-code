package credentialstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
)

// RecoveryCipher loads the device-vault key for one recovery namespace.
// Callers bind each encrypted payload to its storage owner as associated data.
func RecoveryCipher(ctx context.Context, dataDir, namespace string) (cipher.AEAD, error) {
	raw, err := DeviceKey(ctx, dataDir, namespace)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// DeviceKey loads the 32-byte key of one namespace from the device vault and
// makes it at first use.
func DeviceKey(ctx context.Context, dataDir, namespace string) ([]byte, error) {
	if dataDir == "" {
		return nil, errors.New("storage has no device vault")
	}
	slot := Slot{Path: DefaultVaultPath(dataDir), Namespace: namespace, Context: namespace}
	key, err := LoadOrInit(ctx, slot, "key-v1", func(value string) error {
		bytes, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(bytes) != 32 {
			return errors.New("invalid device key")
		}
		return nil
	}, func() (string, error) {
		var bytes [32]byte
		if _, err := rand.Read(bytes[:]); err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(bytes[:]), nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(key.Value())
}
