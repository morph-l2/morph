package alpenglow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/morph-l2/go-ethereum/common/hexutil"
)

// KeyFile is a validator's key on disk. PubKey and PoP are derived from the
// secret key; they are stored so the entry for the validator file can be
// copied without running any tool.
type KeyFile struct {
	SecretKey hexutil.Bytes `json:"secret_key"`
	PubKey    hexutil.Bytes `json:"pubkey"`
	PoP       hexutil.Bytes `json:"pop"`
}

// WriteKeyFile stores a validator key, refusing to overwrite an existing file.
func WriteKeyFile(path string, sk *SecretKey) error {
	data, err := json.MarshalIndent(KeyFile{
		SecretKey: sk.Bytes(),
		PubKey:    sk.PublicKey().Bytes(),
		PoP:       sk.ProvePossession(),
	}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func LoadKeyFile(path string) (*SecretKey, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var file KeyFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	sk, err := SecretKeyFromBytes(file.SecretKey)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return sk, nil
}
