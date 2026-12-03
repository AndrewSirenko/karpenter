package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"csi-volume-slots-webhook/pkg/certs"
	"csi-volume-slots-webhook/pkg/config"
	"csi-volume-slots-webhook/pkg/slots"
	"csi-volume-slots-webhook/pkg/volumes"
	"csi-volume-slots-webhook/pkg/webhook"
)

func main() {
	klog.InitFlags(nil)
	cfgPath := flag.String("config", "/etc/csi-volume-slots/config.yaml", "config file")
	addr := flag.String("addr", ":8443", "listen address; reached only through the ClusterIP Service")
	service := flag.String("service", "csi-volume-slots-webhook", "Service name for the serving certificate")
	secret := flag.String("tls-secret", "csi-volume-slots-webhook-tls", "Secret holding the CA and serving certificate")
	mwc := flag.String("webhook-config", "csi-volume-slots-webhook", "MutatingWebhookConfiguration to inject the CA into")
	resync := flag.Duration("resync", 2*time.Minute, "how often slot usage counts are rebuilt from the cluster")
	flag.Parse()

	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		klog.Fatal("POD_NAMESPACE must be set")
	}
	cfg, err := config.Load(*cfgPath, ns)
	if err != nil {
		klog.Fatal(err)
	}
	klog.InfoS("config", "mode", cfg.Mode, "driver", cfg.DriverName, "defaultLimit", cfg.DefaultLimit, "nodePoolLimits", cfg.NodePoolLimits, "exclude", cfg.ExcludeNamespaces)

	rc, err := rest.InClusterConfig()
	if err != nil {
		klog.Fatal(err)
	}
	rc.QPS, rc.Burst = 100, 200
	client := kubernetes.NewForConfigOrDie(rc)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	cert, err := (&certs.Bootstrap{Client: client, Namespace: ns, SecretName: *secret, ServiceName: *service, WebhookConfig: *mwc}).Ensure(ctx)
	if err != nil {
		klog.Fatal(err)
	}

	alloc := slots.NewAllocator(client, cfg.MaxLimit())
	if cfg.Mode == config.ModeSlots {
		if err := alloc.Resync(ctx); err != nil {
			klog.Fatal(err)
		}
		go func() {
			t := time.NewTicker(*resync)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := alloc.Resync(ctx); err != nil {
						klog.ErrorS(err, "resync")
					}
				}
			}
		}()
	}

	mux := http.NewServeMux()
	mux.Handle("/mutate", &webhook.Handler{Config: cfg, Resolver: &volumes.Resolver{Client: client, Driver: cfg.DriverName}, Allocator: alloc})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	klog.InfoS("serving", "addr", *addr)
	if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		klog.Fatal(err)
	}
}
