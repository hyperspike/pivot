package git

import (
	"bytes"
	"errors"
	"fmt"
	"time"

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

// ErrNoKey is KeyIDs' error for an empty key, as Gitea serves before it
// has imported its signing key.
var ErrNoKey = errors.New("no OpenPGP public key")

// KeyIDs reads the one key in public, an armored OpenPGP public key, and
// returns its IDs in the form Argo CD names keys by: 16 upper-case hex
// digits. id is the primary key's, which argocd-gpg-keys-cm is keyed by.
// signers are the IDs of every key in it that can make a signature: the
// primary key and its signing subkeys. Argo CD's sourceIntegrity policy
// matches the ID of the key that made a signature, and gpg signs with the
// newest signing subkey when there is one, so the policy lists them all.
func KeyIDs(public []byte) (id string, signers []string, err error) {
	if len(bytes.TrimSpace(public)) == 0 {
		return "", nil, ErrNoKey
	}
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(public))
	if err != nil {
		return "", nil, fmt.Errorf("reading OpenPGP public key: %w", err)
	}
	if len(keys) != 1 {
		return "", nil, fmt.Errorf("want one OpenPGP public key, got %d", len(keys))
	}
	if keys[0].PrivateKey != nil {
		return "", nil, fmt.Errorf("got an OpenPGP private key, want a public key")
	}
	signers = signerIDs(keys[0], time.Now())
	if len(signers) == 0 {
		return "", nil, fmt.Errorf("OpenPGP key %s has no key that can sign", keyID(keys[0]))
	}
	return keyID(keys[0]), signers, nil
}

// signerIDs returns the IDs of e's keys that may sign at now: the primary
// key unless its self-signature's flags rule signing out, as gpg's
// certify-only primary keys do, and its subkeys flagged for signing that
// are neither revoked nor expired.
func signerIDs(e *openpgp.Entity, now time.Time) []string {
	var ids []string
	if self := primarySelfSignature(e); self == nil || !self.FlagsValid || self.FlagSign {
		ids = append(ids, keyID(e))
	}
	for i := range e.Subkeys {
		sub := &e.Subkeys[i]
		if sub.Sig == nil || !sub.Sig.FlagsValid || !sub.Sig.FlagSign ||
			sub.Revoked(now) || sub.PublicKey.KeyExpired(sub.Sig, now) {
			continue
		}
		ids = append(ids, hexKeyID(sub.PublicKey.KeyId))
	}
	return ids
}

func primarySelfSignature(e *openpgp.Entity) *packet.Signature {
	if id := e.PrimaryIdentity(); id != nil {
		return id.SelfSignature
	}
	return nil
}

func keyID(e *openpgp.Entity) string {
	return hexKeyID(e.PrimaryKey.KeyId)
}

func hexKeyID(id uint64) string {
	return fmt.Sprintf("%016X", id)
}

// NewBotKey generates an OpenPGP key for a bot that signs its own commits
// to the repository, such as Argo CD Image Updater, as name <email>. It
// returns the armored private key, unencrypted, for the bot's Secret, and
// the armored public key, for Argo CD to trust. Like the bootstrap key,
// its primary key signs.
func NewBotKey(name, email string) (private, public []byte, err error) {
	e, err := openpgp.NewEntity(name, "", email, &packet.Config{
		Algorithm: packet.PubKeyAlgoEdDSA,
		Curve:     packet.Curve25519,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generating %s's signing key: %w", name, err)
	}
	var priv bytes.Buffer
	w, err := armor.Encode(&priv, openpgp.PrivateKeyType, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := e.SerializePrivate(w, nil); err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	priv.WriteByte('\n')
	var pub bytes.Buffer
	if w, err = armor.Encode(&pub, openpgp.PublicKeyType, nil); err != nil {
		return nil, nil, err
	}
	if err := e.Serialize(w); err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	pub.WriteByte('\n')
	return priv.Bytes(), pub.Bytes(), nil
}
