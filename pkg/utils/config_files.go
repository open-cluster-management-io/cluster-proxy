package utils

import (
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"os"
)

// FileSnapshot tracks the contents used to load a configuration without
// retaining private keys. A missing optional file is distinct from an empty one.
type FileSnapshot map[string]fileDigest

type fileDigest struct {
	sum     [sha256.Size]byte
	missing bool
}

// SnapshotProxyFiles validates the serving key pair and records the inputs
// that should trigger a restart when they change.
func SnapshotProxyFiles(certPath, keyPath string, paths ...string) (FileSnapshot, error) {
	files := make(FileSnapshot)
	cert, err := files.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	key, err := files.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return nil, fmt.Errorf("load serving key pair %s and %s: %w", certPath, keyPath, err)
	}

	for _, path := range paths {
		if _, err := files.ReadFile(path); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// Record stores the digest of a file already read by a configuration loader.
func (s FileSnapshot) Record(path string, data []byte) error {
	if path == "" {
		return nil
	}
	return s.recordDigest(path, fileDigest{sum: sha256.Sum256(data)})
}

func (s FileSnapshot) recordDigest(path string, digest fileDigest) error {
	if previous, ok := s[path]; ok && digest != previous {
		return fmt.Errorf("%s changed while loading configuration", path)
	}
	s[path] = digest
	return nil
}

func (s FileSnapshot) ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if recordErr := s.recordDigest(path, fileDigest{missing: true}); recordErr != nil {
			return nil, recordErr
		}
	}
	if err != nil {
		return nil, err
	}
	return data, s.Record(path, data)
}

func (s FileSnapshot) Changed() (bool, error) {
	for path, digest := range s {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) && digest.missing {
			continue
		}
		if err != nil {
			return false, err
		}
		if digest.missing || sha256.Sum256(data) != digest.sum {
			return true, nil
		}
	}
	return false, nil
}
