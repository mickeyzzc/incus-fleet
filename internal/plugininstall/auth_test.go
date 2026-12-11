package plugininstall

import (
	"strings"
	"testing"
)

func TestInstanceConfigWithAuth(t *testing.T) {
	req := &Request{
		Config:          map[string]string{"oci.entrypoint": "/svc"},
		ServiceAuthUser: "fleet",
	}
	config, err := instanceConfigWithAuth(req)
	if err != nil {
		t.Fatalf("instanceConfigWithAuth() error = %v", err)
	}
	username, password := EntrypointBasicAuth(config["oci.entrypoint"])
	if username != "fleet" || len(password) < 16 {
		t.Fatalf("auth = %q/%q", username, password)
	}
	if strings.Contains(req.Config["oci.entrypoint"], "httpAuth") {
		t.Fatalf("request config was mutated: %q", req.Config["oci.entrypoint"])
	}

	fresh, err := instanceConfigWithAuth(req)
	if err != nil {
		t.Fatalf("instanceConfigWithAuth() error = %v", err)
	}
	if fresh["oci.entrypoint"] == config["oci.entrypoint"] {
		t.Fatal("expected a fresh password per call")
	}

	plain, err := instanceConfigWithAuth(&Request{Config: map[string]string{"oci.entrypoint": "/svc"}})
	if err != nil || plain["oci.entrypoint"] != "/svc" {
		t.Fatalf("plain config = %#v err=%v", plain, err)
	}
}

func TestEntrypointBasicAuth(t *testing.T) {
	user, password := EntrypointBasicAuth("/victoria-logs-prod -retentionPeriod=7d -httpAuth.username=fleet -httpAuth.password=s3cret")
	if user != "fleet" || password != "s3cret" {
		t.Fatalf("auth = %q/%q", user, password)
	}
	if user, password := EntrypointBasicAuth("/victoria-logs-prod -retentionPeriod=7d"); user != "" || password != "" {
		t.Fatalf("unexpected auth = %q/%q", user, password)
	}
}
