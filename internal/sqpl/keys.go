package sqpl

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/openpcc/twoway"
)

type GatewayKey struct {
	KEM        string    `json:"kem,omitempty"`
	ID         uint8     `json:"key_id"`
	PrivateKey string    `json:"private_key"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type PublicKeyConfig struct {
	Keys      string    `json:"ohttp_keys_hex"`
	ExpiresAt time.Time `json:"expires_at"`
}

func GenerateKey(id uint8, expiresAt time.Time) (GatewayKey, PublicKeyConfig, error) {
	return GenerateGatewayKey(id, expiresAt, HybridKEM)
}

func GenerateGatewayKey(id uint8, expiresAt time.Time, name string) (GatewayKey, PublicKeyConfig, error) {
	k, err := gatewayKEM(name)
	if err != nil || name == "" {
		return GatewayKey{}, PublicKeyConfig{}, errors.New("choose xwing or x25519 for a new gateway key")
	}
	if !expiresAt.After(time.Now()) {
		return GatewayKey{}, PublicKeyConfig{}, errors.New("key expiry must be in the future")
	}
	public, private, err := k.Scheme().GenerateKeyPair()
	if err != nil {
		return GatewayKey{}, PublicKeyConfig{}, err
	}
	secret, err := private.MarshalBinary()
	if err != nil {
		return GatewayKey{}, PublicKeyConfig{}, err
	}
	pub, err := public.MarshalBinary()
	if err != nil {
		return GatewayKey{}, PublicKeyConfig{}, err
	}
	kem, kdf, aead := gatewaySuite(k).Params()
	// Encode one RFC 9458 key configuration followed by one symmetric suite.
	config := []byte{id}
	config = binary.BigEndian.AppendUint16(config, uint16(kem))
	config = append(config, pub...)
	config = binary.BigEndian.AppendUint16(config, 4)
	config = binary.BigEndian.AppendUint16(config, uint16(kdf))
	config = binary.BigEndian.AppendUint16(config, uint16(aead))
	collection := binary.BigEndian.AppendUint16(nil, uint16(len(config)))
	collection = append(collection, config...)
	return GatewayKey{KEM: name, ID: id, PrivateKey: hex.EncodeToString(secret), ExpiresAt: expiresAt},
		PublicKeyConfig{Keys: hex.EncodeToString(collection), ExpiresAt: expiresAt}, nil
}

func WriteGatewayKeyFile(path string, key GatewayKey) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode([]GatewayKey{key}), f.Close())
}

func ReadGatewayKeyFile(path string) ([]GatewayKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0o077 != 0 || stat.Size() > 64<<10 {
		return nil, errors.New("key file must be a private regular file of at most 64 KiB")
	}
	decoder := json.NewDecoder(io.LimitReader(f, 64<<10))
	decoder.DisallowUnknownFields()
	var keys []GatewayKey
	if err := decoder.Decode(&keys); err != nil {
		return nil, errors.New("invalid gateway key file")
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid trailing gateway key data")
	}
	return keys, nil
}

type keyReceiver struct {
	receiver  *twoway.RequestReceiver
	expiresAt time.Time
}

func receiversFor(keys []GatewayKey) (map[uint8]keyReceiver, error) {
	if len(keys) == 0 || len(keys) > 256 {
		return nil, errors.New("gateway requires 1–256 keys")
	}
	receivers := make(map[uint8]keyReceiver, len(keys))
	for _, key := range keys {
		if _, exists := receivers[key.ID]; exists || key.ExpiresAt.IsZero() {
			return nil, errors.New("gateway keys require unique IDs and expiry times")
		}
		k, err := gatewayKEM(key.KEM)
		if err != nil {
			return nil, err
		}
		raw, err := hex.DecodeString(key.PrivateKey)
		if err != nil || len(raw) != k.Scheme().PrivateKeySize() {
			return nil, errors.New("invalid gateway private key")
		}
		private, err := k.Scheme().UnmarshalBinaryPrivateKey(raw)
		clear(raw)
		if err != nil {
			return nil, errors.New("invalid gateway private key")
		}
		receiver, err := twoway.NewRequestReceiver(gatewaySuite(k), key.ID, private, nil)
		if err != nil {
			return nil, err
		}
		receivers[key.ID] = keyReceiver{receiver: receiver, expiresAt: key.ExpiresAt}
	}
	return receivers, nil
}
