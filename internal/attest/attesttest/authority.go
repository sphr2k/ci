// Package attesttest is a signing authority in memory. It answers like the one of GitHub, for one job.
package attesttest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/digitorus/timestamp"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"

	"github.com/sphr2k/ci/internal/attest"
)

// Authority issues certificates and timestamps for Job. Other requests go to Next.
type Authority struct {
	Job  attest.Job
	Next http.RoundTripper

	t                            *testing.T
	certificate, timestamp       *x509.Certificate
	certificateKey, timestampKey *ecdsa.PrivateKey
	root, stampRoot              *x509.Certificate
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// New returns the authority of a job.
func New(t *testing.T, job attest.Job, next http.RoundTripper) *Authority {
	t.Helper()
	a := &Authority{t: t, Job: job, Next: next}
	top, topKey, err := ca.GenerateRootCa()
	if err != nil {
		t.Fatal(err)
	}
	if a.certificate, a.certificateKey, err = ca.GenerateFulcioIntermediate(top, topKey); err != nil {
		t.Fatal(err)
	}
	stamps, stampsKey, err := ca.GenerateTSAIntermediate(top, topKey)
	if err != nil {
		t.Fatal(err)
	}
	a.timestampKey = must[*ecdsa.PrivateKey](t)(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	a.timestamp = must[*x509.Certificate](t)(ca.GenerateTSALeafCert(time.Now().Add(-time.Minute), a.timestampKey, stamps, stampsKey))
	a.root, a.stampRoot = top, stamps
	return a
}

type trust struct {
	root.BaseTrustedMaterial
	certificates []root.CertificateAuthority
	timestamps   []root.TimestampingAuthority
}

func (t *trust) FulcioCertificateAuthorities() []root.CertificateAuthority { return t.certificates }
func (t *trust) TimestampingAuthorities() []root.TimestampingAuthority     { return t.timestamps }

// Trust is what a reader of this authority trusts.
func (a *Authority) Trust() root.TrustedMaterial {
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	return &trust{
		certificates: []root.CertificateAuthority{&root.FulcioCertificateAuthority{Root: a.root, Intermediates: []*x509.Certificate{a.certificate},
			ValidityPeriodStart: from, ValidityPeriodEnd: to}},
		timestamps: []root.TimestampingAuthority{&root.SigstoreTimestampingAuthority{Root: a.root, Intermediates: []*x509.Certificate{a.stampRoot},
			Leaf: a.timestamp, ValidityPeriodStart: from, ValidityPeriodEnd: to}},
	}
}

// Token returns an identity token of the job.
func (a *Authority) Token(_ context.Context, audience string) (string, error) {
	claims := map[string]any{}
	raw := must[[]byte](a.t)(json.Marshal(a.Job))
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", err
	}
	claims["aud"], claims["iss"], claims["sub"] = audience, "https://token.actions.githubusercontent.com", "repo:"+a.Job.Repository
	raw = must[[]byte](a.t)(json.Marshal(claims))
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".c2ln", nil
}

func (a *Authority) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := httptest.NewRecorder()
	switch r.URL.Host {
	case "fulcio.githubapp.com":
		a.issue(answer, r)
	case "timestamp.githubapp.com":
		a.stamp(answer, r)
	default:
		return a.Next.RoundTrip(r)
	}
	response := answer.Result()
	response.Request = r
	return response, nil
}

func (a *Authority) issue(w http.ResponseWriter, r *http.Request) {
	var request struct {
		PublicKeyRequest struct{ PublicKey struct{ Content string } }
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	block, _ := pem.Decode([]byte(request.PublicKeyRequest.PublicKey.Content))
	key := must[any](a.t)(x509.ParsePKIXPublicKey(block.Bytes))
	const github = "https://github.com/"
	signer := must[*url.URL](a.t)(url.Parse(github + a.Job.JobWorkflow))
	source := github + a.Job.Repository
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(9 * time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}, URIs: []*url.URL{signer}}
	add := func(number int, value []byte) {
		template.ExtraExtensions = append(template.ExtraExtensions, pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, number}, Value: value})
	}
	// The first extensions hold plain text, the later ones an ASN.1 string.
	add(1, []byte("https://token.actions.githubusercontent.com"))
	add(5, []byte(a.Job.Repository))
	add(6, []byte(a.Job.Ref))
	for number, value := range map[int]string{8: "https://token.actions.githubusercontent.com", 9: signer.String(), 10: a.Job.JobRevision,
		11: a.Job.Runner, 12: source, 13: a.Job.Commit, 14: a.Job.Ref, 18: github + a.Job.Workflow, 21: a.Job.Invocation()} {
		add(number, must[[]byte](a.t)(asn1.MarshalWithParams(value, "utf8")))
	}
	leaf := must[[]byte](a.t)(x509.CreateCertificate(rand.Reader, template, a.certificate, key, a.certificateKey))
	text := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}))
	_ = json.NewEncoder(w).Encode(map[string]any{"signedCertificateEmbeddedSct": map[string]any{"chain": map[string]any{"certificates": []string{text}}}})
}

func (a *Authority) stamp(w http.ResponseWriter, r *http.Request) {
	request := must[*timestamp.Request](a.t)(timestamp.ParseRequest(must[[]byte](a.t)(io.ReadAll(r.Body))))
	result := timestamp.Timestamp{HashAlgorithm: request.HashAlgorithm, HashedMessage: request.HashedMessage, Time: time.Now(),
		Policy: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 2}, ExtraExtensions: request.Extensions}
	_, _ = w.Write(must[[]byte](a.t)(result.CreateResponseWithOpts(a.timestamp, a.timestampKey, crypto.SHA256)))
}
