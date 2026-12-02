package sqpl

import (
	"bytes"
	"encoding/hex"
	"io"
	"net/http"
	"testing"

	"github.com/openpcc/bhttp"
	"github.com/openpcc/twoway"
)

func fromHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Published ciphertext and plaintext from RFC 9458 Appendix A.
func TestRFC9458AppendixA(t *testing.T) {
	secret := fromHex(t, "3c168975674b2fa8e465970b79c8dcf09f1c741626480bd4c6162fc5b6a98e1a")
	request := fromHex(t, "010020000100014b28f881333e7c164ffc499ad9796f877f4e1051ee6d31bad19dec96c208b4726374e469135906992e1268c594d2a10c695d858c40a026e7965e7d86b83dd440b2c0185204b4d63525")
	wantRequest := fromHex(t, "00034745540568747470730b6578616d706c652e636f6d012f")
	wantResponse := fromHex(t, "c789e7151fcba46158ca84b04464910d86f9013e404feea014e7be4a441f234f857fbd")
	key, err := pilotKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := twoway.NewRequestReceiver(pilotSuite(), 1, key, bytes.NewReader(wantResponse[:16]))
	if err != nil {
		t.Fatal(err)
	}
	opener, err := receiver.NewRequestOpener(bytes.NewReader(request), []byte(requestLabel))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(opener)
	if err != nil || !bytes.Equal(plain, wantRequest) {
		t.Fatalf("request plaintext = %x, err = %v", plain, err)
	}
	inner, err := new(bhttp.RequestDecoder).DecodeRequest(t.Context(), bytes.NewReader(explicitRequestHeaders(plain)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inner.Body.Close() }()
	if inner.Method != http.MethodGet || inner.Host != "example.com" || inner.RequestURI != "/" {
		t.Fatalf("unexpected request control data: %s %s %s", inner.Method, inner.Host, inner.RequestURI)
	}
	response := fromHex(t, "0140c8")
	decoded, err := new(bhttp.ResponseDecoder).DecodeResponse(t.Context(), bytes.NewReader(append(bytes.Clone(response), 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = decoded.Body.Close() }()
	if decoded.StatusCode != http.StatusOK {
		t.Fatalf("decoded status = %d", decoded.StatusCode)
	}
	sealer, err := opener.NewResponseSealer(bytes.NewReader(response), []byte(responseLabel))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := io.ReadAll(sealer)
	if err != nil || !bytes.Equal(sealed, wantResponse) {
		t.Fatalf("response ciphertext = %x, err = %v", sealed, err)
	}
}
