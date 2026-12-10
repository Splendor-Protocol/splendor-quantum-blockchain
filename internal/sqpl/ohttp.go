package sqpl

import (
	"bytes"
	"fmt"
	"io"

	"github.com/cloudflare/circl/hpke"
	"github.com/cloudflare/circl/kem"
	"github.com/quic-go/quic-go/quicvarint"
)

const (
	RelayPath           = "/sqpl/relay"
	GatewayPath         = "/sqpl/gateway"
	RequestContentType  = "message/ohttp-req"
	ResponseContentType = "message/ohttp-res"

	requestLabel  = "message/bhttp request"
	responseLabel = "message/bhttp response"
)

const HybridKEM = "xwing"
const LegacyKEM = "x25519"

func gatewayKEM(name string) (hpke.KEM, error) {
	switch name {
	case HybridKEM:
		return hpke.KEM_XWING, nil
	case "", LegacyKEM:
		return hpke.KEM_X25519_HKDF_SHA256, nil // legacy key files have no suite field
	default:
		return 0, fmt.Errorf("unsupported gateway KEM %q", name)
	}
}

func gatewaySuite(k hpke.KEM) hpke.Suite {
	return hpke.NewSuite(k, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES128GCM)
}

// Classical suite used by the RFC interoperability fixture.
const pilotKEM = hpke.KEM_X25519_HKDF_SHA256

func pilotSuite() hpke.Suite {
	return hpke.NewSuite(pilotKEM, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES128GCM)
}

func pilotKey(raw []byte) (kem.PrivateKey, error) {
	return pilotKEM.Scheme().UnmarshalBinaryPrivateKey(raw)
}

// RFC 9458 Appendix A ends the binary request after the control data. The
// decoder needs an explicit empty header section at that exact boundary.
func explicitRequestHeaders(plain []byte) []byte {
	r := bytes.NewReader(plain)
	frame, err := quicvarint.Read(r)
	if err != nil || (frame != 0 && frame != 2) {
		return plain
	}
	for range 4 {
		size, err := quicvarint.Read(r)
		if err != nil || size > uint64(r.Len()) {
			return plain
		}
		if _, err := r.Seek(int64(size), io.SeekCurrent); err != nil {
			return plain
		}
	}
	if r.Len() == 0 {
		return append(plain, 0)
	}
	return plain
}
