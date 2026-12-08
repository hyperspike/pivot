package git

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// newSigningKey generates the OpenPGP key pivot signs the infra repo's
// bootstrap commits with. It only ever lives in memory: once pivot exits
// nobody can sign with it, while its public key stays trusted so the
// commits it signed keep verifying. The primary key signs; Argo CD matches
// the ID of the key that made a signature, so that ID is the one to trust.
func newSigningKey() (*openpgp.Entity, error) {
	e, err := openpgp.NewEntity(Name, "bootstrap", Email, &packet.Config{
		Algorithm: packet.PubKeyAlgoEdDSA,
		Curve:     packet.Curve25519,
	})
	if err != nil {
		return nil, fmt.Errorf("generating the commit signing key: %w", err)
	}
	return e, nil
}

// SigningKey returns the ID and armored public key of the key the
// repository's commits are signed with.
func (s *Spool) SigningKey() (id string, public []byte, err error) {
	if s.signKey == nil {
		return "", nil, fmt.Errorf("the repository has no signing key")
	}
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", nil, err
	}
	if err := s.signKey.Serialize(w); err != nil {
		return "", nil, err
	}
	if err := w.Close(); err != nil {
		return "", nil, err
	}
	buf.WriteByte('\n')
	return keyID(s.signKey), buf.Bytes(), nil
}

// KeyID returns the ID of the one key in public, an armored OpenPGP public
// key, in the form Argo CD names keys by: 16 upper-case hex digits.
func KeyID(public []byte) (string, error) {
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(public))
	if err != nil {
		return "", fmt.Errorf("reading OpenPGP public key: %w", err)
	}
	if len(keys) != 1 {
		return "", fmt.Errorf("want one OpenPGP public key, got %d", len(keys))
	}
	if keys[0].PrivateKey != nil {
		return "", fmt.Errorf("got an OpenPGP private key, want a public key")
	}
	return keyID(keys[0]), nil
}

func keyID(e *openpgp.Entity) string {
	return strings.ToUpper(fmt.Sprintf("%016x", e.PrimaryKey.KeyId))
}
