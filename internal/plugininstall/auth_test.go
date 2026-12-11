package plugininstall

import "testing"

func TestEntrypointBasicAuth(t *testing.T) {
	user, password := EntrypointBasicAuth("/victoria-logs-prod -retentionPeriod=7d -httpAuth.username=fleet -httpAuth.password=s3cret")
	if user != "fleet" || password != "s3cret" {
		t.Fatalf("auth = %q/%q", user, password)
	}
	if user, password := EntrypointBasicAuth("/victoria-logs-prod -retentionPeriod=7d"); user != "" || password != "" {
		t.Fatalf("unexpected auth = %q/%q", user, password)
	}
}
