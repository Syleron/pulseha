package security

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// EnsureCertificates gives this node a usable certificate, generating one only
// when what is on disk cannot be used.
//
// The point of the check is stability, not speed (docs/TEST-PLAN.md #111 and
// ADR-0005). GenerateCertificates is unguarded and rewrites all four files on
// every daemon start — observed on a lab appliance with the CA written at
// 07:55:31 against a process start of 07:55:30 — so a node's identity changed
// every time it restarted. That is survivable while nothing depends on the
// identity, and it is the first thing that has to stop being true for trust to
// be an allowlist: a certificate that changes on restart cannot be in one.
//
// The hostname is only what a new certificate is issued to. It is not checked
// against the certificate on disk; see certsUnusable for why.
//
// Returns whether it generated, and why. The reason is for the caller's logger
// rather than this package's: nothing calls SetLevel on the logger here, so a
// line written from this package cannot reach the journal at any logging_level
// (#61).
func EnsureCertificates(hostname string) (generated bool, reason string, err error) {
	if err := os.MkdirAll(CertDir, 0755); err != nil {
		return false, "", fmt.Errorf("failed to create cert directory: %v", err)
	}

	if reason := certsUnusable(CertDir); reason != "" {
		if err := GenerateCertificates(hostname); err != nil {
			return false, reason, err
		}
		return true, reason, nil
	}
	return false, "", nil
}

// certsUnusable reports why the certificates on disk cannot be used, or "" when
// they can.
//
// **Usable means the files are there, they parse, and the node certificate
// belongs to the node key. Nothing else** (ADR-0007). A node's identity is its
// key pair, pinned by the cluster as the hash of its certificate: VerifyPeer
// compares bytes and never reads a date or a name. So nothing about the
// certificate's dates or subject makes it less of an identity, and replacing it
// for one of those reasons is not a renewal but a new identity the cluster has
// never heard of.
//
// That used to happen, on three triggers this function no longer has:
//
//   - expiry, and a 30-day renewal window before it, against a node certificate
//     issued for one year;
//   - a hostname that no longer matched the certificate's subject; and
//   - a node certificate not signed by the CA on disk.
//
// Under tls_mode=required each one cut the node off from its cluster for good.
// The renewed certificate is in nobody's trust set, so the peers refuse every
// call from the node, including the config push that would publish the new
// certificate, and EnforceIdentityGuard then holds it in maintenance with a
// hand re-join as the only way out. Every required node would have hit the first
// trigger at its first restart after about eleven months -- usually an update.
//
// The CA is only the issuer of the node certificate. The cluster trusts no CA
// (ADR-0005), so a CA that does not match, or has expired, changes nothing that
// any peer checks.
//
// A reason rather than a bool, because "the daemon replaced this node's identity"
// is something an operator should be able to find the cause of afterwards.
//
// Every failure is a reason to regenerate rather than an error to return. What is
// on disk is this node's own identity and nothing else's, so replacing it when it
// cannot be read costs nothing that was working.
func certsUnusable(dir string) string {
	if _, reason := loadCert(filepath.Join(dir, "ca.crt"), "CA certificate"); reason != "" {
		return reason
	}
	if _, reason := loadKey(filepath.Join(dir, "ca.key"), "CA key"); reason != "" {
		return reason
	}
	nodeCert, reason := loadCert(filepath.Join(dir, "pulseha.crt"), "node certificate")
	if reason != "" {
		return reason
	}
	nodeKey, reason := loadKey(filepath.Join(dir, "pulseha.key"), "node key")
	if reason != "" {
		return reason
	}

	// The pair has to belong together, because a certificate whose key is gone
	// cannot be served: the handshake would fail on every connection. The two
	// files are written separately, so a crash between the renames can leave
	// exactly this.
	if pub, ok := nodeCert.PublicKey.(*rsa.PublicKey); !ok || pub.N.Cmp(nodeKey.N) != 0 {
		return "node certificate does not match the node key on disk"
	}

	return ""
}

func loadCert(path, what string) (*x509.Certificate, string) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, what + " is missing"
		}
		return nil, what + " could not be read: " + err.Error()
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, what + " is not a PEM certificate"
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, what + " could not be parsed: " + err.Error()
	}
	return cert, ""
}

func loadKey(path, what string) (*rsa.PrivateKey, string) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, what + " is missing"
		}
		return nil, what + " could not be read: " + err.Error()
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, what + " is not PEM"
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, what + " could not be parsed: " + err.Error()
	}
	return key, ""
}
