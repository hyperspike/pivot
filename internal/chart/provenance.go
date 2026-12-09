package chart

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"sigs.k8s.io/yaml"
)

// verifyProvenance checks prov, a Helm provenance file, the way helm verify
// does: it must be clearsigned by one of signers, name the chart and version
// asked for, and give archive's SHA-256 for the chart's file. It returns
// the signing key's fingerprint.
//
// A .prov is a clearsigned message of two YAML documents split by a "..."
// line: the chart's Chart.yaml, then a "files" map from the chart's file
// name, <name>-<version>.tgz, to "sha256:<hex>".
func verifyProvenance(prov []byte, name, version string, archive []byte, signers openpgp.EntityList) (string, error) {
	// clearsign.Decode skips anything before the message, which nobody
	// signed, and the .prov is kept and pushed on as it is.
	if !bytes.HasPrefix(bytes.TrimLeft(prov, " \t\r\n"), []byte("-----BEGIN PGP SIGNED MESSAGE-----")) {
		return "", errors.New("the provenance file has data before its signed message")
	}
	block, rest := clearsign.Decode(prov)
	if block == nil {
		return "", errors.New("the provenance file isn't a clearsigned message")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return "", errors.New("the provenance file has data after its signature")
	}
	signer, err := block.VerifySignature(signers, nil)
	if err != nil {
		return "", fmt.Errorf("the provenance file's signature: %w", err)
	}

	parts := bytes.Split(block.Plaintext, []byte("\n...\n"))
	if len(parts) != 2 {
		return "", errors.New("the provenance file doesn't have a chart and a files section")
	}
	var meta struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := yaml.Unmarshal(parts[0], &meta); err != nil {
		return "", fmt.Errorf("reading the provenance file's chart: %w", err)
	}
	// A signature for another chart, or another version of this one, is
	// a valid signature too, so the signed name and version must match.
	if meta.Name != name || meta.Version != version {
		return "", fmt.Errorf("the provenance file is signed for %s %s", meta.Name, meta.Version)
	}
	var sums struct {
		Files map[string]string `json:"files"`
	}
	if err := yaml.Unmarshal(parts[1], &sums); err != nil {
		return "", fmt.Errorf("reading the provenance file's files: %w", err)
	}
	file := name + "-" + version + ".tgz"
	signed, ok := sums.Files[file]
	if !ok {
		return "", fmt.Errorf("the provenance file has no digest for %s", file)
	}
	sum := sha256.Sum256(archive)
	if got := "sha256:" + hex.EncodeToString(sum[:]); !strings.EqualFold(signed, got) {
		return "", fmt.Errorf("the chart's digest is %s, signed %s", got, signed)
	}
	return fingerprint(signer), nil
}

func fingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}
