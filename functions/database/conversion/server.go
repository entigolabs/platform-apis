package conversion

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	keyCA   = "ca.crt"
	keyCert = "tls.crt"
	keyKey  = "tls.key"

	// certValidity is long enough that the certificates outlive any deployment.
	certValidity = 20 * 365 * 24 * time.Hour

	// keyCABundle holds the CA, base64-encoded as a CRD's caBundle, in the ConfigMap a Kyverno
	// policy reads. The CA is public; the ConfigMap keeps the serving key out of Kyverno's reach.
	keyCABundle = "caBundle"

	syncInterval = time.Minute
)

// XRDs are the composite resource definitions whose conversions the webhook serves.
var XRDs = []string{"postgresqlusers.database.entigo.com", "postgresqldatabases.database.entigo.com"}

var (
	xrdGVK         = schema.GroupVersionKind{Group: "apiextensions.crossplane.io", Version: "v2", Kind: "CompositeResourceDefinition"}
	compositionGVK = schema.GroupVersionKind{Group: "apiextensions.crossplane.io", Version: "v1", Kind: "Composition"}
)

// Server answers the API server's ConversionReview requests for PostgreSQLUser and
// PostgreSQLDatabase.
type Server struct {
	Log         logging.Logger
	Kube        client.Client
	Namespace   string
	SecretName  string
	ConfigMap   string
	ServiceName string
	Address     string
}

// Run keeps the webhook's CA and serving certificate in its Secret and serves conversions until ctx
// ends.
func (s *Server) Run(ctx context.Context) error {
	cert, caBundle, err := s.certificate(ctx)
	if err != nil {
		return err
	}
	if err := s.publishCA(ctx, caBundle); err != nil {
		return err
	}
	s.replaceCompositions(ctx)
	go s.syncXRDs(ctx, caBundle)
	mux := http.NewServeMux()
	mux.HandleFunc("/convert", s.handle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{
		Addr:              s.Address,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	s.Log.Info("Serving conversions", "address", s.Address)
	if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// certificate reads the serving certificate and the CA from the Secret, creating the Secret first
// if no replica has.
func (s *Server) certificate(ctx context.Context) (tls.Certificate, string, error) {
	nn := types.NamespacedName{Namespace: s.Namespace, Name: s.SecretName}
	sec := &corev1.Secret{}
	err := s.Kube.Get(ctx, nn, sec)
	if kerrors.IsNotFound(err) {
		data, genErr := generate(s.ServiceName, s.Namespace)
		if genErr != nil {
			return tls.Certificate{}, "", genErr
		}
		sec = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.SecretName},
			Type:       corev1.SecretTypeTLS,
			Data:       data,
		}
		err = s.Kube.Create(ctx, sec)
		if kerrors.IsAlreadyExists(err) {
			// Another replica created it first.
			err = s.Kube.Get(ctx, nn, sec)
		}
	}
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("cannot get Secret %s: %w", nn, err)
	}
	cert, err := tls.X509KeyPair(sec.Data[keyCert], sec.Data[keyKey])
	return cert, base64.StdEncoding.EncodeToString(sec.Data[keyCA]), err
}

// publishCA writes the CA to the ConfigMap the Kyverno policy reads.
func (s *Server) publishCA(ctx context.Context, caBundle string) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.ConfigMap}}
	_, err := controllerutil.CreateOrUpdate(ctx, s.Kube, cm, func() error {
		cm.Data = map[string]string{keyCABundle: caBundle}
		return nil
	})
	if err != nil {
		return fmt.Errorf("cannot write ConfigMap %s/%s: %w", s.Namespace, s.ConfigMap, err)
	}
	return nil
}

// replaceCompositions deletes each Composition that still composes v1alpha1, so that its package
// creates it again for v1alpha2. A Composition's type is immutable, and Crossplane keeps an
// existing composite resource on the Composition of the name it was created with, so the name
// stays and the Composition is replaced. Until the package creates it again, the composite
// resources fail to reconcile and their composed resources stay as they are.
func (s *Server) replaceCompositions(ctx context.Context) {
	for _, name := range XRDs {
		comp := &unstructured.Unstructured{}
		comp.SetGroupVersionKind(compositionGVK)
		if err := s.Kube.Get(ctx, types.NamespacedName{Name: name}, comp); err != nil {
			if client.IgnoreNotFound(err) != nil {
				s.Log.Info("Cannot read the Composition", "composition", name, "error", err)
			}
			continue
		}
		if v, _, _ := unstructured.NestedString(comp.Object, "spec", "compositeTypeRef", "apiVersion"); v != V1alpha1 {
			continue
		}
		s.Log.Info("Replacing the v1alpha1 Composition", "composition", name)
		if err := s.Kube.Delete(ctx, comp, client.Preconditions{UID: new(comp.GetUID())}); client.IgnoreNotFound(err) != nil {
			s.Log.Info("Cannot delete the Composition", "composition", name, "error", err)
		}
	}
}

// syncXRDs writes the webhook's Service namespace and CA into each XRD that lacks them, until ctx
// ends. The Kyverno policy writes them on every later write of an XRD; this covers an XRD that
// existed before the CA did.
func (s *Server) syncXRDs(ctx context.Context, caBundle string) {
	t := time.NewTicker(syncInterval)
	defer t.Stop()
	for {
		for _, name := range XRDs {
			if err := s.syncXRD(ctx, name, caBundle); err != nil {
				s.Log.Info("Cannot write the conversion CA to the XRD", "xrd", name, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) syncXRD(ctx context.Context, name, caBundle string) error {
	xrd := &unstructured.Unstructured{}
	xrd.SetGroupVersionKind(xrdGVK)
	if err := s.Kube.Get(ctx, types.NamespacedName{Name: name}, xrd); err != nil {
		return client.IgnoreNotFound(err)
	}
	cc, _, _ := unstructured.NestedMap(xrd.Object, "spec", "conversion", "webhook", "clientConfig")
	ns, _, _ := unstructured.NestedString(cc, "service", "namespace")
	if cc == nil || (cc["caBundle"] == caBundle && ns == s.Namespace) {
		return nil
	}
	patch := map[string]interface{}{"spec": map[string]interface{}{"conversion": map[string]interface{}{
		"webhook": map[string]interface{}{"clientConfig": map[string]interface{}{
			"caBundle": caBundle,
			"service":  map[string]interface{}{"namespace": s.Namespace},
		}},
	}}}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	s.Log.Info("Writing the conversion CA to the XRD", "xrd", name)
	return s.Kube.Patch(ctx, xrd, client.RawPatch(types.MergePatchType, raw))
}

// generate returns a CA and a serving certificate it signs for the webhook's Service.
func generate(service, namespace string) (map[string][]byte, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: service + "-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	host := service + "." + namespace + ".svc"
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{service, service + "." + namespace, host, host + ".cluster.local"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(certValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return map[string][]byte{
		keyCA:   caPEM,
		keyCert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyKey:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	review := &apiextensionsv1.ConversionReview{}
	if err := json.Unmarshal(body, review); err != nil || review.Request == nil {
		http.Error(w, "cannot read ConversionReview", http.StatusBadRequest)
		return
	}
	review.Response = Review(review.Request)
	review.Request = nil
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(review); err != nil {
		s.Log.Info("Cannot write ConversionReview", "error", err)
	}
}

// Review converts every object of a request, or fails the whole request.
func Review(req *apiextensionsv1.ConversionRequest) *apiextensionsv1.ConversionResponse {
	resp := &apiextensionsv1.ConversionResponse{UID: req.UID}
	for _, raw := range req.Objects {
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(raw.Raw); err != nil {
			return failed(resp, err)
		}
		out, err := Convert(obj, req.DesiredAPIVersion)
		if err != nil {
			return failed(resp, err)
		}
		b, err := out.MarshalJSON()
		if err != nil {
			return failed(resp, err)
		}
		resp.ConvertedObjects = append(resp.ConvertedObjects, runtime.RawExtension{Raw: b})
	}
	resp.Result = metav1.Status{Status: metav1.StatusSuccess}
	return resp
}

func failed(resp *apiextensionsv1.ConversionResponse, err error) *apiextensionsv1.ConversionResponse {
	resp.ConvertedObjects = nil
	resp.Result = metav1.Status{Status: metav1.StatusFailure, Message: err.Error()}
	return resp
}
