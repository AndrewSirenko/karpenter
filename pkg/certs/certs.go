// Package certs creates a self-signed CA and serving certificate once, stores
// them in a Secret so every replica serves the same chain, and injects the CA
// into the MutatingWebhookConfiguration.
package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const validity = 365 * 24 * time.Hour

type Bootstrap struct {
	Client        kubernetes.Interface
	Namespace     string
	SecretName    string
	ServiceName   string
	WebhookConfig string
}

// Ensure returns the serving certificate, creating and storing it on first run,
// and writes the CA into every webhook of the configuration.
func (b *Bootstrap) Ensure(ctx context.Context) (tls.Certificate, error) {
	s, err := b.Client.CoreV1().Secrets(b.Namespace).Get(ctx, b.SecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		s, err = b.create(ctx)
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair(s.Data[corev1.TLSCertKey], s.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parsing serving cert: %w", err)
	}
	return cert, b.inject(ctx, s.Data["ca.crt"])
}

func (b *Bootstrap) create(ctx context.Context) (*corev1.Secret, error) {
	caPEM, certPEM, keyPEM, err := Generate(DNSNames(b.ServiceName, b.Namespace), time.Now())
	if err != nil {
		return nil, err
	}
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: b.SecretName, Namespace: b.Namespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"ca.crt": caPEM, corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
	created, err := b.Client.CoreV1().Secrets(b.Namespace).Create(ctx, s, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return b.Client.CoreV1().Secrets(b.Namespace).Get(ctx, b.SecretName, metav1.GetOptions{})
	}
	if err == nil {
		klog.InfoS("created serving certificate", "secret", klog.KObj(created))
	}
	return created, err
}

func (b *Bootstrap) inject(ctx context.Context, ca []byte) error {
	mwc, err := b.Client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, b.WebhookConfig, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting webhook configuration: %w", err)
	}
	var ops []map[string]any
	for i := range mwc.Webhooks {
		ops = append(ops, map[string]any{"op": "replace", "path": fmt.Sprintf("/webhooks/%d/clientConfig/caBundle", i), "value": ca})
	}
	p, _ := json.Marshal(ops)
	_, err = b.Client.AdmissionregistrationV1().MutatingWebhookConfigurations().Patch(ctx, b.WebhookConfig, types.JSONPatchType, p, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("injecting caBundle: %w", err)
	}
	klog.InfoS("injected caBundle", "webhookConfiguration", b.WebhookConfig, "webhooks", len(mwc.Webhooks))
	return nil
}

func DNSNames(svc, ns string) []string {
	return []string{svc, svc + "." + ns, svc + "." + ns + ".svc", svc + "." + ns + ".svc.cluster.local"}
}

// Generate returns PEM encoded CA cert, serving cert and serving key.
func Generate(dnsNames []string, now time.Time) (caPEM, certPEM, keyPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "csi-volume-slots-webhook-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	return n
}
