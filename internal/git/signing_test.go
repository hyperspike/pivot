package git

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"go.uber.org/zap"
)

// signedSpool returns a Spool on a new repository in a temp dir, signing
// with a fresh key, as CreateRepo makes it.
func signedSpool(t *testing.T) *Spool {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := newSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	return &Spool{Path: dir, Repo: repo, signKey: key, ctx: context.Background(), log: zap.NewNop().Sugar()}
}

func TestCommitsVerifyAgainstSigningKey(t *testing.T) {
	s := signedSpool(t)
	for _, f := range []string{"a.yaml", "b.yaml"} {
		if err := os.WriteFile(filepath.Join(s.Path, f), []byte("x: 1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.AddExisting(f); err != nil {
			t.Fatal(err)
		}
	}
	id, public, err := s.SigningKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 16 || strings.ToUpper(id) != id {
		t.Errorf("key ID %q: want 16 upper-case hex digits", id)
	}
	if got, signers, err := KeyIDs(public); err != nil || got != id || len(signers) != 1 || signers[0] != id {
		t.Errorf("KeyIDs(public) = %q, %v, %v; want %q, [%[3]q]", got, signers, err, id)
	}
	if !bytes.Contains(public, []byte("BEGIN PGP PUBLIC KEY BLOCK")) {
		t.Errorf("public key is not armored:\n%s", public)
	}
	if bytes.Contains(public, []byte("PRIVATE")) {
		t.Error("SigningKey leaked the private key")
	}

	head, err := s.Repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	iter, err := s.Repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for c, err := iter.Next(); err == nil; c, err = iter.Next() {
		n++
		if c.PGPSignature == "" {
			t.Errorf("commit %q is not signed", c.Message)
			continue
		}
		e, err := c.Verify(string(public))
		if err != nil {
			t.Errorf("commit %q doesn't verify: %v", c.Message, err)
			continue
		}
		if keyID(e) != id {
			t.Errorf("commit %q signed by %s, want %s", c.Message, keyID(e), id)
		}
	}
	if n != 2 {
		t.Errorf("checked %d commits, want 2", n)
	}

	// A different key mustn't verify them.
	other := signedSpool(t)
	_, otherPublic, err := other.SigningKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(string(otherPublic)); err == nil {
		t.Error("commit verified against another key")
	}
}

func TestKeyIDRejects(t *testing.T) {
	a, b := signedSpool(t), signedSpool(t)
	var both bytes.Buffer
	bw, err := armor.Encode(&both, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Spool{a, b} {
		if err := s.signKey.Serialize(bw); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Close(); err != nil {
		t.Fatal(err)
	}
	var private bytes.Buffer
	w, err := armor.Encode(&private, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.signKey.SerializePrivate(w, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string][]byte{
		"empty":       nil,
		"garbage":     []byte("<html>not a key</html>"),
		"two keys":    both.Bytes(),
		"private key": private.Bytes(),
	} {
		if id, _, err := KeyIDs(in); err == nil {
			t.Errorf("%s: KeyIDs = %q, want an error", name, id)
		}
	}
	if _, _, err := KeyIDs([]byte(" \n")); !errors.Is(err, ErrNoKey) {
		t.Errorf("KeyIDs(blank) = %v, want ErrNoKey", err)
	}
}

// TestKeyIDsListsSigningSubkeys checks KeyIDs on a key laid out as gpg
// lays out a key with a separate signing subkey: the signature on a commit
// is the subkey's, so Argo CD's policy must list its ID.
func TestKeyIDsListsSigningSubkeys(t *testing.T) {
	e, err := openpgp.NewEntity("Gitea", "", "noreply@gitea.pivot.svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.AddSigningSubkey(nil); err != nil {
		t.Fatal(err)
	}
	var public bytes.Buffer
	w, err := armor.Encode(&public, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	id, signers, err := KeyIDs(public.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if id != keyID(e) {
		t.Errorf("id = %s, want the primary key's, %s", id, keyID(e))
	}
	// NewEntity adds an encryption subkey, which can't sign; then the
	// signing subkey.
	want := []string{keyID(e), hexKeyID(e.Subkeys[1].PublicKey.KeyId)}
	if strings.Join(signers, ",") != strings.Join(want, ",") {
		t.Errorf("signers = %v, want %v", signers, want)
	}
}

// TestSignerIDsSkipsKeysThatCantSign checks that a certify-only primary
// key and an expired signing subkey aren't trusted as signers.
func TestSignerIDsSkipsKeysThatCantSign(t *testing.T) {
	e, err := openpgp.NewEntity("Gitea", "", "noreply@gitea.pivot.svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.AddSigningSubkey(&packet.Config{KeyLifetimeSecs: 3600}); err != nil {
		t.Fatal(err)
	}
	if err := e.AddSigningSubkey(nil); err != nil {
		t.Fatal(err)
	}
	expiring, current := hexKeyID(e.Subkeys[1].PublicKey.KeyId), hexKeyID(e.Subkeys[2].PublicKey.KeyId)
	now := time.Now()

	if got, want := signerIDs(e, now), []string{keyID(e), expiring, current}; !slices.Equal(got, want) {
		t.Errorf("signers = %v, want %v", got, want)
	}
	if got, want := signerIDs(e, now.Add(2*time.Hour)), []string{keyID(e), current}; !slices.Equal(got, want) {
		t.Errorf("signers once a subkey expired = %v, want %v", got, want)
	}
	e.PrimaryIdentity().SelfSignature.FlagSign = false
	if got, want := signerIDs(e, now), []string{expiring, current}; !slices.Equal(got, want) {
		t.Errorf("signers with a certify-only primary key = %v, want %v", got, want)
	}
}

// A bot's key signs with its primary key, unencrypted, so gpg can use it
// with no passphrase, and its public half names the key that signs.
func TestNewBotKey(t *testing.T) {
	private, public, err := NewBotKey("image-updater", "image-updater@noreply.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(public, []byte("PRIVATE")) {
		t.Fatal("the public key holds the private one")
	}
	id, signers, err := KeyIDs(public)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(signers, id) {
		t.Errorf("signers %v don't include the primary key %s", signers, id)
	}
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(private))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].PrivateKey == nil || keys[0].PrivateKey.Encrypted {
		t.Fatalf("want one unencrypted private key, got %d", len(keys))
	}
	var sig bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sig, keys[0], strings.NewReader("commit"), nil); err != nil {
		t.Fatal(err)
	}
	ring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(public))
	if err != nil {
		t.Fatal(err)
	}
	signer, err := openpgp.CheckArmoredDetachedSignature(ring, strings.NewReader("commit"), &sig, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := hexKeyID(signer.PrimaryKey.KeyId); got != id {
		t.Errorf("signed by %s, want %s", got, id)
	}
}
