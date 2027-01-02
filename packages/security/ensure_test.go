package security

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// certFixture generates a real set of certificates into a temp dir and returns
// it, along with the bytes of each file as first written.
func certFixture(t *testing.T, hostname string) (dir string, before map[string][]byte) {
	t.Helper()

	dir = t.TempDir()
	prev := CertDir
	CertDir = dir
	t.Cleanup(func() { CertDir = prev })

	if err := GenerateCertificates(hostname); err != nil {
		t.Fatalf("GenerateCertificates: %v", err)
	}

	before = map[string][]byte{}
	for _, name := range []string{"ca.crt", "ca.key", "pulseha.crt", "pulseha.key"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		before[name] = b
	}
	return dir, before
}

func filesUnchanged(t *testing.T, dir string, before map[string][]byte) bool {
	t.Helper()

	for name, want := range before {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != string(want) {
			return false
		}
	}
	return true
}

// Regression for docs/TEST-PLAN.md #111's prerequisite, and ADR-0005's first
// consequence: a certificate that changes on restart cannot be in an allowlist.
//
// GenerateCertificates rewrote all four files unconditionally, so a node's
// identity changed every time the daemon came up — observed on a lab appliance
// with the CA written one second after the process started.
func TestUsableCertificatesAreKept(t *testing.T) {
	dir, before := certFixture(t, "node-a")

	for i := range 3 {
		generated, reason, err := EnsureCertificates("node-a")
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if generated {
			t.Fatalf("run %d regenerated usable certificates (%s)", i, reason)
		}
	}
	if !filesUnchanged(t, dir, before) {
		t.Error("certificate files changed while being kept; the identity is not stable")
	}
}

// The positive control. Without it, a check that never regenerates anything would
// satisfy the test above by doing nothing at all.
func TestCertificatesAreGeneratedWhenMissing(t *testing.T) {
	dir := t.TempDir()
	prev := CertDir
	CertDir = dir
	t.Cleanup(func() { CertDir = prev })

	generated, reason, err := EnsureCertificates("node-a")
	if err != nil {
		t.Fatalf("EnsureCertificates: %v", err)
	}
	if !generated {
		t.Fatal("nothing generated into an empty directory")
	}
	if !strings.Contains(reason, "missing") {
		t.Errorf("reason = %q, want it to say what was missing", reason)
	}
	for _, name := range []string{"ca.crt", "ca.key", "pulseha.crt", "pulseha.key"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was not written: %v", name, err)
		}
	}
}

// Each way the material on disk can be unusable, and each one has to be caught:
// what is there is only this node's own identity, so replacing what cannot be
// read costs nothing that was working.
func TestUnusableCertificatesAreReplaced(t *testing.T) {
	cases := map[string]struct {
		break_ func(t *testing.T, dir string)
		want   string
	}{
		"a missing file": {
			break_: func(t *testing.T, dir string) { os.Remove(filepath.Join(dir, "ca.crt")) },
			want:   "missing",
		},
		"a truncated file": {
			break_: func(t *testing.T, dir string) {
				os.WriteFile(filepath.Join(dir, "pulseha.crt"), []byte("not pem"), 0644)
			},
			want: "not a PEM certificate",
		},
		"a node key that does not belong to the node certificate": {
			// The half-written state: the two files are written separately, so a
			// crash between the renames can leave a certificate whose key is gone,
			// and that certificate cannot be served.
			break_: func(t *testing.T, dir string) {
				other := t.TempDir()
				prev := CertDir
				CertDir = other
				if err := GenerateCertificates("node-a"); err != nil {
					t.Fatalf("second identity: %v", err)
				}
				CertDir = prev
				b, _ := os.ReadFile(filepath.Join(other, "pulseha.key"))
				os.WriteFile(filepath.Join(dir, "pulseha.key"), b, 0600)
			},
			want: "does not match the node key",
		},
		"a deleted node key": {
			break_: func(t *testing.T, dir string) { os.Remove(filepath.Join(dir, "pulseha.key")) },
			want:   "node key is missing",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir, _ := certFixture(t, "node-a")
			tc.break_(t, dir)

			generated, reason, err := EnsureCertificates("node-a")
			if err != nil {
				t.Fatalf("EnsureCertificates: %v", err)
			}
			if !generated {
				t.Fatalf("kept unusable certificates (reason %q)", reason)
			}
			if !strings.Contains(reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", reason, tc.want)
			}
		})
	}
}

// A node's identity is its key pair, pinned by the hash of its certificate, so
// nothing about the certificate's subject, dates or issuer is a reason to
// replace it (END-3614, ADR-0007). Under tls_mode=required a replacement is a
// certificate in nobody's trust set, and the node is cut off from its cluster.
//
// Each case is one of the triggers the check used to have. The negative control
// is TestUnusableCertificatesAreReplaced: the same EnsureCertificates still
// regenerates when the key pair is missing or unreadable.
func TestTheIdentityIsKeptWhateverTheCertificateSays(t *testing.T) {
	cases := map[string]struct {
		hostname string
		break_   func(t *testing.T, dir string)
	}{
		"a renamed host": {hostname: "node-b"},
		"a node certificate inside the old renewal window": {
			hostname: "node-a",
			break_: func(t *testing.T, dir string) {
				rewriteNodeCert(t, dir, time.Now().AddDate(0, 0, 5))
			},
		},
		"an expired node certificate": {
			hostname: "node-a",
			break_: func(t *testing.T, dir string) {
				rewriteNodeCert(t, dir, time.Now().AddDate(0, 0, -1))
			},
		},
		"a node certificate signed by a different CA": {
			hostname: "node-a",
			break_: func(t *testing.T, dir string) {
				other := t.TempDir()
				prev := CertDir
				CertDir = other
				if err := GenerateCertificates("node-a"); err != nil {
					t.Fatalf("second CA: %v", err)
				}
				CertDir = prev
				for _, name := range []string{"ca.crt", "ca.key"} {
					b, _ := os.ReadFile(filepath.Join(other, name))
					os.WriteFile(filepath.Join(dir, name), b, 0600)
				}
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir, _ := certFixture(t, "node-a")
			if tc.break_ != nil {
				tc.break_(t, dir)
			}
			before := map[string][]byte{}
			for _, f := range []string{"ca.crt", "ca.key", "pulseha.crt", "pulseha.key"} {
				b, err := os.ReadFile(filepath.Join(dir, f))
				if err != nil {
					t.Fatalf("read %s: %v", f, err)
				}
				before[f] = b
			}

			generated, reason, err := EnsureCertificates(tc.hostname)
			if err != nil {
				t.Fatalf("EnsureCertificates: %v", err)
			}
			if generated {
				t.Fatalf("replaced this node's identity (reason %q)", reason)
			}
			if !filesUnchanged(t, dir, before) {
				t.Error("certificate files changed although nothing was generated")
			}
		})
	}
}

// rewriteNodeCert re-issues the node certificate in dir with the given NotAfter,
// signed by the CA in dir and over the same node key, so the only thing that
// differs is the date.
func rewriteNodeCert(t *testing.T, dir string, notAfter time.Time) {
	t.Helper()

	caCert, reason := loadCert(filepath.Join(dir, "ca.crt"), "CA certificate")
	if reason != "" {
		t.Fatal(reason)
	}
	caKey, reason := loadKey(filepath.Join(dir, "ca.key"), "CA key")
	if reason != "" {
		t.Fatal(reason)
	}
	nodeCert, reason := loadCert(filepath.Join(dir, "pulseha.crt"), "node certificate")
	if reason != "" {
		t.Fatal(reason)
	}
	nodeKey, reason := loadKey(filepath.Join(dir, "pulseha.key"), "node key")
	if reason != "" {
		t.Fatal(reason)
	}

	tmpl := *nodeCert
	tmpl.NotBefore = notAfter.AddDate(-1, 0, 0)
	tmpl.NotAfter = notAfter
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, caCert, &nodeKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("re-issue: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "pulseha.crt"), pemBytes, 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
}
