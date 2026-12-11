package httpapi

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/mickeyzzc/incus-fleet/internal/plugininstall"
)

// instanceServiceAuth reads the OCI entrypoint of an installed service and
// returns its basic-auth credentials. It stays empty when the instance has no
// auth flags, so plugins without auth keep working.
func (a *API) instanceServiceAuth(_ context.Context, cluster, instance string) (string, string) {
	if a.instances == nil || strings.TrimSpace(cluster) == "" || strings.TrimSpace(instance) == "" {
		return "", ""
	}
	detail, err := a.instances.Get(cluster, instance)
	if err != nil {
		return "", ""
	}

	return plugininstall.EntrypointBasicAuth(detail.Config["oci.entrypoint"])
}

// basicAuthHeader renders an Authorization header value.
func basicAuthHeader(username, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}
