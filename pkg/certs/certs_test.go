package certs

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestGenerateVerifies(t *testing.T) {
	names := DNSNames("svc", "ns")
	caPEM, certPEM, _, err := Generate(names, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("bad CA PEM")
	}
	b, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if _, err := cert.Verify(x509.VerifyOptions{DNSName: n, Roots: pool}); err != nil {
			t.Fatalf("verify %s: %v", n, err)
		}
	}
	if _, err := cert.Verify(x509.VerifyOptions{DNSName: "evil.example.com", Roots: pool}); err == nil {
		t.Fatal("cert verified for a foreign name")
	}
}

func TestEnsureCreatesOnceAndInjects(t *testing.T) {
	c := fake.NewClientset(&admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "mwc"},
		Webhooks:   []admissionregistrationv1.MutatingWebhook{{Name: "a.example.com"}},
	})
	b := &Bootstrap{Client: c, Namespace: "ns", SecretName: "tls", ServiceName: "svc", WebhookConfig: "mwc"}
	first, err := b.Ensure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.Ensure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(first.Certificate[0]) != string(second.Certificate[0]) {
		t.Fatal("second Ensure generated a new certificate")
	}
	s, _ := c.CoreV1().Secrets("ns").Get(context.Background(), "tls", metav1.GetOptions{})
	mwc, _ := c.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(context.Background(), "mwc", metav1.GetOptions{})
	if string(mwc.Webhooks[0].ClientConfig.CABundle) != string(s.Data["ca.crt"]) {
		t.Fatal("caBundle not injected")
	}
}
