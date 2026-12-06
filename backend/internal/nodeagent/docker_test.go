package nodeagent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCredentialsSurviveReconstruction(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	first, err := NewDocker("/unused.sock", directory)
	if err != nil {
		t.Fatal(err)
	}
	value, err := first.credentials("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewDocker("/unused.sock", directory)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := second.credentials("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	if err != nil || value != replay {
		t.Fatalf("credentials changed: %v", err)
	}
	path := filepath.Join(directory, "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb.json")
	if err = os.Symlink(filepath.Join(directory, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.json"), path); err != nil {
		t.Fatal(err)
	}
	if _, err = second.credentials("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"); err == nil {
		t.Fatal("followed credential symlink")
	}
}
func TestFixedRuntimeAndRetry(t *testing.T) {
	for _, mode := range []string{"local", "pilot", "managed", "managed-enrollment"} {
		t.Run(mode, func(t *testing.T) { testFixedRuntimeAndRetry(t, mode) })
	}
}
func testFixedRuntimeAndRetry(t *testing.T, mode string) {
	pilot, managed, enrolling := mode == "pilot", mode == "managed" || mode == "managed-enrollment", mode == "managed-enrollment"
	id := "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	configurations := map[string]map[string]any{}
	networks := map[string]map[string]any{}
	running := map[string]bool{}
	creates := map[string]int{}
	restarts := map[string]int{}
	started := map[string]string{}
	failRestart := false
	readOnly := false
	failStop := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if readOnly && r.Method != "GET" {
			t.Error("inspection mutated Docker")
			w.WriteHeader(500)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v1.44")
		switch {
		case path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 8, "MemTotal": 8 << 30})
		case path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == "GET" && strings.HasPrefix(path, "/images/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:" + strings.Repeat("a", 64), "RepoDigests": []string{"ghcr.io/bluesky-social/pds@" + strings.Split(PDSImage, "@")[1]}, "Config": map[string]any{"Labels": map[string]string{"org.opencontainers.image.version": "0.4.5036"}}})
		case r.Method == "GET" && strings.HasPrefix(path, "/containers/"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			payload, exists := configurations[name]
			if !exists {
				w.WriteHeader(404)
				return
			}
			host := payload["HostConfig"].(map[string]any)
			mounts := []map[string]any{}
			if values, ok := host["Mounts"].([]any); ok {
				for _, value := range values {
					mount := value.(map[string]any)
					mounts = append(mounts, map[string]any{"Type": mount["Type"], "Name": mount["Source"], "Destination": mount["Target"], "RW": true})
				}
			}
			if values, ok := host["Binds"].([]any); ok {
				for _, value := range values {
					parts := strings.Split(value.(string), ":")
					mounts = append(mounts, map[string]any{"Type": "bind", "Source": parts[0], "Destination": parts[1], "RW": false})
				}
			}
			slices.Reverse(mounts) // Engine inspection does not promise mount order.
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": name, "Image": "sha256:" + strings.Repeat("a", 64), "Config": payload, "HostConfig": host, "Mounts": mounts, "State": map[string]any{"Running": running[name], "StartedAt": started[name], "Health": map[string]string{"Status": "healthy"}}, "NetworkSettings": map[string]any{"Networks": func() map[string]any {
				if config, ok := payload["NetworkingConfig"].(map[string]any); ok {
					return config["EndpointsConfig"].(map[string]any)
				}
				return map[string]any{host["NetworkMode"].(string): map[string]any{}}
			}(), "Ports": map[string]any{}}})
		case r.Method == "GET" && strings.HasPrefix(path, "/networks/"):
			network, ok := networks[strings.TrimPrefix(path, "/networks/")]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(network)
		case path == "/networks/create":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			payload["Driver"] = "bridge"
			networks[payload["Name"].(string)] = payload
			w.WriteHeader(201)
		case r.Method == "GET":
			w.WriteHeader(404)
		case path == "/containers/create":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			name := r.URL.Query().Get("name")
			host := payload["HostConfig"].(map[string]any)
			if strings.HasPrefix(name, "pds-ass-tenant-") {
				if payload["Image"] != PDSImage || host["Memory"] != float64(768<<20) || host["NanoCpus"] != float64(1e9) || host["PidsLimit"] != float64(128) {
					t.Error("PDS policy missing")
				}
				if _, ok := host["Binds"]; ok {
					t.Error("PDS host bind mount allowed")
				}
			} else if strings.HasPrefix(name, "pds-ass-enrollment-") {
				if payload["Image"] != PDSImage {
					t.Error("unpinned enrollment guard image")
				}
			} else if payload["Image"] != CaddyImage {
				t.Error("unpinned ingress image")
			}
			configurations[name] = payload
			creates[name]++
			w.WriteHeader(201)
		case strings.HasSuffix(path, "/start"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/start")
			if !running[name] {
				started[name] = time.Now().UTC().Format(time.RFC3339Nano)
			}
			running[name] = true
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/restart"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/restart")
			if failRestart {
				w.WriteHeader(500)
				return
			}
			started[name] = time.Now().UTC().Format(time.RFC3339Nano)
			running[name] = true
			restarts[name]++
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/stop"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/stop")
			if failStop && strings.HasPrefix(name, "pds-ass-tenant-") {
				w.WriteHeader(500)
				return
			}
			running[name] = false
			w.WriteHeader(204)
		default:
			w.WriteHeader(201)
		}
	}))
	defer server.Close()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	docker := &Docker{client: &http.Client{Transport: &rewriteTransport{base: server.URL, transport: http.DefaultTransport}}, directory: directory}
	if pilot {
		policy := testPilotPolicy()
		policy.InstanceID = id
		if err := docker.EnablePilot(writePilotPolicy(t, policy)); err != nil {
			t.Fatal(err)
		}
	}
	ensure := docker.Ensure
	if managed {
		if err := docker.EnableManagedEndpoints(); err != nil {
			t.Fatal(err)
		}
		if enrolling {
			mail := writeManagedMail(t, ManagedMail{EmailFrom: "info@subcult.tv", SMTPURL: "smtps://user:secret@smtp-relay.brevo.com:465"}, 0600)
			if err := docker.EnableManagedMail(mail); err != nil {
				t.Fatal(err)
			}
			if err := docker.EnableManagedEnrollment(); err != nil {
				t.Fatal(err)
			}
		}
		ensure = docker.EnsureManaged
	}
	for i := 0; i < 2; i++ {
		result, err := ensure(context.Background(), id)
		if err != nil || result.State != "running" || result.Endpoint != docker.endpoint(id) {
			t.Fatalf("reconciliation: %+v %v", result, err)
		}
	}
	if creates["pds-ass-tenant-"+id] != 1 || creates["pds-ass-edge-"+id] != 1 {
		t.Fatalf("duplicate resources: %+v", creates)
	}
	if pilot || managed {
		network := networks[docker.tenantNetwork(id)]
		if network["Internal"] != false {
			t.Fatal("pilot cannot reach real PLC or SMTP")
		}
		network["Internal"] = true
		if _, err := docker.Status(context.Background(), id); err == nil {
			t.Fatal("accepted network policy drift")
		}
		network["Internal"] = false
		configuration := docker.ingressConfiguration(id)
		if managed {
			identity, err := docker.readManagedIdentity(id)
			if err != nil || !strings.Contains(configuration, identity.Hostname) || strings.Contains(configuration, "Account creation is closed") != !enrolling {
				t.Fatal("managed ingress registration policy differs from the opt-in", err)
			}
			if enrolling {
				guard := configurations["pds-ass-enrollment-"+id]
				if guard == nil || creates["pds-ass-enrollment-"+id] != 1 || guard["HostConfig"].(map[string]any)["NetworkMode"] != "pds-ass-managed-tenant-"+id+"-network" || !running["pds-ass-enrollment-"+id] {
					t.Fatal("managed first-account guard missing or outside the managed tenant network")
				}
				if env := configurations["pds-ass-tenant-"+id]["Env"].([]any); !slices.Contains(env, any("PDS_EMAIL_FROM_ADDRESS=info@subcult.tv")) {
					t.Fatal("managed runtime created without managed mail")
				}
			}
			if _, err := docker.Ensure(context.Background(), id); err == nil {
				t.Fatal("private reconciliation adopted managed state")
			}
		} else if !strings.Contains(configuration, "Pilot account creation is closed") || !strings.Contains(configuration, docker.pilot.Hostname) {
			t.Fatal("pilot ingress lacks closed registration and public hostname")
		}
	}
	edge := configurations["pds-ass-edge-"+id]
	if edge["User"] != privateFileUser() || !strings.Contains(docker.ingressConfiguration(id), ":8443 {") {
		t.Fatal("private ingress does not use the agent identity and unprivileged listener")
	}
	if caps := edge["HostConfig"].(map[string]any)["CapAdd"].([]any); len(caps) != 1 || caps[0] != "NET_BIND_SERVICE" {
		t.Fatal("private ingress changes the pinned executable capability")
	}
	readOnly = true
	docker.healthProbe = func(context.Context, string) bool { return true }
	result, err := docker.Status(context.Background(), id)
	if err != nil || !result.Healthy || result.Release == nil || result.Release.ImageRef != PDSImage {
		t.Fatalf("inspection: %+v %v", result, err)
	}
	certificate, err := docker.IngressCertificate(context.Background(), id)
	if !pilot && (err != nil || strings.Contains(certificate.Certificate, "PRIVATE KEY") || certificate.Validate(id) != nil) {
		t.Fatalf("read-only public ingress certificate: %v", err)
	}
	for _, user := range []string{"", "0", "12345:12345"} {
		edge["User"] = user
		if _, err = docker.Status(context.Background(), id); err == nil {
			t.Fatal("inspection accepted a changed private-file reader")
		}
	}
	edge["User"] = privateFileUser()
	running["pds-ass-tenant-"+id] = false
	result, err = docker.Status(context.Background(), id)
	if err != nil || result.Healthy || result.State != "starting" {
		t.Fatalf("stopped inspection: %+v %v", result, err)
	}
	if managed {
		// A cold host restart leaves both retained containers stopped without a lifecycle hold.
		running["pds-ass-edge-"+id] = false
		readOnly = false
		credentials, err := os.ReadFile(filepath.Join(directory, id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := os.ReadFile(filepath.Join(directory, id+managedIdentitySuffix))
		if err != nil {
			t.Fatal(err)
		}
		reconstructed := &Docker{client: docker.client, directory: directory, healthProbe: docker.healthProbe}
		if err := reconstructed.EnableManagedEndpoints(); err != nil {
			t.Fatal(err)
		}
		if enrolling {
			reconstructed.managedMail, reconstructed.managedEnrollment = docker.managedMail, true
		}
		result, err := reconstructed.EnsureManaged(context.Background(), id)
		if err != nil || !result.Healthy || result.Endpoint != docker.endpoint(id) || !running["pds-ass-edge-"+id] {
			t.Fatal("cold managed reconciliation did not resume retained resources", result, err)
		}
		afterCredentials, err := os.ReadFile(filepath.Join(directory, id+".json"))
		if err != nil || string(afterCredentials) != string(credentials) {
			t.Fatal("cold reconciliation replaced credentials", err)
		}
		afterReceipt, err := os.ReadFile(filepath.Join(directory, id+managedIdentitySuffix))
		if err != nil || string(afterReceipt) != string(receipt) || creates["pds-ass-tenant-"+id] != 1 || creates["pds-ass-edge-"+id] != 1 {
			t.Fatal("cold reconciliation replaced identity/resources", err)
		}
		afterCertificate, err := reconstructed.IngressCertificate(context.Background(), id)
		if err != nil || afterCertificate.Certificate != certificate.Certificate {
			t.Fatal("cold reconciliation replaced ingress trust", err)
		}
		// Issue #234: a cold restart after the retained identity expired renews it with
		// the same key instead of refusing the edge. The new pin needs republication.
		running["pds-ass-tenant-"+id] = false
		running["pds-ass-edge-"+id] = false
		tlsPath := filepath.Join(directory, id+"-tls.pem")
		key := rewriteLocalIdentity(t, tlsPath, func(c *x509.Certificate) {
			c.NotBefore = time.Now().Add(-8 * 24 * time.Hour)
			c.NotAfter = time.Now().Add(-time.Hour)
		})
		result, err = reconstructed.EnsureManaged(context.Background(), id)
		if err != nil || !result.Healthy || !running["pds-ass-edge-"+id] || creates["pds-ass-edge-"+id] != 1 {
			t.Fatal("expired retained identity blocked cold reconciliation", result, err)
		}
		renewed, err := reconstructed.IngressCertificate(context.Background(), id)
		if err != nil || renewed.Certificate == certificate.Certificate {
			t.Fatal("expired ingress identity was not renewed", err)
		}
		if pair, err := tls.LoadX509KeyPair(tlsPath, tlsPath); err != nil || !key.Equal(pair.PrivateKey) {
			t.Fatal("renewal replaced the retained ingress key", err)
		}
		if restarts["pds-ass-edge-"+id] != 0 {
			t.Fatal("stopped edge was restarted instead of started")
		}
		// A running edge keeps its mounted certificate, so renewal must restart it.
		expire := func() {
			rewriteLocalIdentity(t, tlsPath, func(c *x509.Certificate) {
				c.NotBefore = time.Now().Add(-8 * 24 * time.Hour)
				c.NotAfter = time.Now().Add(-time.Hour)
			})
		}
		expire()
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err != nil || restarts["pds-ass-edge-"+id] != 1 {
			t.Fatal("running edge kept its expired certificate", err, restarts)
		}
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err != nil || restarts["pds-ass-edge-"+id] != 1 {
			t.Fatal("current identity restarted the edge", err, restarts)
		}
		// A drifted edge is refused before its identity is reissued.
		expire()
		before, err := os.ReadFile(tlsPath)
		if err != nil {
			t.Fatal(err)
		}
		edge := configurations["pds-ass-edge-"+id]
		edge["User"] = "0"
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err == nil {
			t.Fatal("drifted edge accepted")
		}
		if after, err := os.ReadFile(tlsPath); err != nil || !bytes.Equal(before, after) || restarts["pds-ass-edge-"+id] != 1 {
			t.Fatal("drifted edge identity was reissued or restarted", err)
		}
		edge["User"] = privateFileUser()
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err != nil || restarts["pds-ass-edge-"+id] != 2 {
			t.Fatal("restored edge did not renew", err, restarts)
		}
		// A restart that fails after the renewed file is in place is retried next time.
		// The edge has run for a while before its identity expires. Backdate its start:
		// file mtimes come from the kernel's coarse clock, which can lag time.Now() by a
		// few milliseconds, so a start recorded just before renewal can look newer.
		started["pds-ass-edge-"+id] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
		expire()
		failRestart = true
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err == nil {
			t.Fatal("failed edge restart reported success")
		}
		failRestart = false
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err != nil || restarts["pds-ass-edge-"+id] != 3 {
			t.Fatal("lost edge restart was not retried", err, restarts)
		}
		if _, err = reconstructed.EnsureManaged(context.Background(), id); err != nil || restarts["pds-ass-edge-"+id] != 3 {
			t.Fatal("served identity restarted the edge again", err, restarts)
		}
	}
	running["pds-ass-tenant-"+id] = true
	readOnly = false
	// An interrupted stop retains its private hold. Ensure cannot restart ingress.
	suspend := ServiceRequest{Ticket: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Generation: 1, State: "suspended"}
	failStop = true
	if _, err = docker.Service(context.Background(), id, suspend); err == nil {
		t.Fatal("failed stop reported success")
	}
	if running["pds-ass-edge-"+id] {
		t.Fatal("ingress remained active after partial stop")
	}
	readOnly = true
	result, err = ensure(context.Background(), id)
	if err != nil || result.State != "suspended" || result.Healthy {
		t.Fatal("reconciliation undid interrupted suspension")
	}
	lease, err := docker.readServiceLease(id)
	if err != nil || lease.Phase != "pending" {
		t.Fatal("failed stop lost durable hold")
	}
	readOnly = false
	failStop = false
	if _, err = docker.Service(context.Background(), id, suspend); err != nil {
		t.Fatal(err)
	}
	if running["pds-ass-tenant-"+id] || running["pds-ass-edge-"+id] {
		t.Fatal("suspension left a writer running")
	}
	resume := ServiceRequest{Ticket: "cccccccc-cccc-4ccc-cccc-cccccccccccc", Generation: 2, State: "running"}
	// A suspension that outlives the identity resumes with a reissued one on the same key.
	tlsPath := filepath.Join(directory, id+"-tls.pem")
	key := rewriteLocalIdentity(t, tlsPath, func(c *x509.Certificate) {
		c.NotBefore = time.Now().Add(-8 * 24 * time.Hour)
		c.NotAfter = time.Now().Add(-time.Hour)
	})
	edgeRestarts := restarts["pds-ass-edge-"+id]
	if _, err = docker.Service(context.Background(), id, resume); err != nil {
		t.Fatal(err)
	}
	if _, err = docker.readLocalCertificate(id); err != nil || restarts["pds-ass-edge-"+id] != edgeRestarts+1 {
		t.Fatal("resume kept the expired ingress identity", err)
	}
	if pair, err := tls.LoadX509KeyPair(tlsPath, tlsPath); err != nil || !key.Equal(pair.PrivateKey) {
		t.Fatal("resume replaced the retained ingress key", err)
	}
	readOnly = true
	if _, err = docker.Service(context.Background(), id, suspend); err == nil {
		t.Fatal("stale suspension overwrote resume")
	}
	conflict := resume
	conflict.State = "suspended"
	if _, err = docker.Service(context.Background(), id, conflict); err == nil {
		t.Fatal("same generation accepted a different action")
	}
	result, err = docker.Status(context.Background(), id)
	if err != nil || !result.Healthy {
		t.Fatal("resume did not restore healthy retained runtime")
	}
	if creates["pds-ass-tenant-"+id] != 1 || creates["pds-ass-edge-"+id] != 1 {
		t.Fatal("lifecycle recreated retained resources")
	}
	credentialPath := filepath.Join(directory, id+".json")
	credential, err := os.ReadFile(credentialPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(credentialPath); err != nil {
		t.Fatal(err)
	}
	if _, err = docker.Status(context.Background(), id); err == nil {
		t.Fatal("inspection accepted missing credentials")
	}
	if _, err = os.Stat(credentialPath); !os.IsNotExist(err) {
		t.Fatal("inspection recreated credentials")
	}
	if err = os.WriteFile(credentialPath, credential, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = docker.Status(context.Background(), "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"); err == nil {
		t.Fatal("inspection created missing runtime")
	}
	readOnly = false
	// A healthy process with a different advertised endpoint cannot qualify as this PDS.
	configurations["pds-ass-tenant-"+id]["Env"] = []string{"PDS_HOSTNAME=foreign.localhost"}
	if _, err := docker.Status(context.Background(), id); err == nil {
		t.Fatal("accepted mismatched runtime identity")
	}
}

type rewriteTransport struct {
	base      string
	transport http.RoundTripper
}

func (r *rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	target, _ := http.NewRequest(request.Method, r.base+request.URL.RequestURI(), nil)
	clone.URL = target.URL
	return r.transport.RoundTrip(clone)
}

func TestMeasuredCapacityBounds(t *testing.T) {
	for _, entry := range []struct {
		name     string
		cpus     int
		memory   int64
		expected int
	}{{"host overhead", 1, 8 << 30, 0}, {"memory exhaustion", 8, 2 << 30, 0}, {"one instance", 8, (2 << 30) + (896 << 20), 1}, {"qualification ceiling", 16, 32 << 30, 2}} {
		t.Run(entry.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/info") {
					_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": entry.cpus, "MemTotal": entry.memory})
				} else {
					_ = json.NewEncoder(w).Encode([]any{})
				}
			}))
			defer server.Close()
			docker := &Docker{client: &http.Client{Transport: &rewriteTransport{base: server.URL, transport: http.DefaultTransport}}}
			capacity, err := docker.Capacity(context.Background())
			if err != nil || capacity.MaximumSlots != entry.expected {
				t.Fatalf("capacity: %+v %v", capacity, err)
			}
		})
	}
}

func TestOperatorCapacityStillReservesMeasuredResources(t *testing.T) {
	for _, entry := range []struct {
		name              string
		cpus              int
		memory            int64
		ceiling, expected int
	}{{"three measured tenants", 8, 8 << 30, 3, 3}, {"CPU remains bounded", 3, 8 << 30, 8, 1}, {"memory remains bounded", 8, 2<<30 + 960<<20, 8, 1}, {"operator reduction", 8, 8 << 30, 1, 1}} {
		t.Run(entry.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/info") {
					_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": entry.cpus, "MemTotal": entry.memory})
				} else {
					_ = json.NewEncoder(w).Encode([]any{})
				}
			}))
			defer server.Close()
			docker := &Docker{client: &http.Client{Transport: &rewriteTransport{base: server.URL, transport: http.DefaultTransport}}}
			docker.EnableLocalIdentityFixtures()
			if err := docker.SetCapacityCeiling(entry.ceiling); err != nil {
				t.Fatal(err)
			}
			capacity, err := docker.Capacity(context.Background())
			if err != nil || capacity.MaximumSlots != entry.expected {
				t.Fatal("operator ceiling bypassed measured resource policy")
			}
		})
	}
	for _, maximum := range []int{-1, 0, 9, 1000} {
		if err := (&Docker{}).SetCapacityCeiling(maximum); err == nil {
			t.Fatal("unbounded ceiling accepted")
		}
	}
}
