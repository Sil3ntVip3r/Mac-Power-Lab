package config

import (
	"strings"
	"testing"
)

func TestBackendLauncherAuthenticatesExpectedLoopbackStatusContract(t *testing.T) {
	text := readSwiftUIFile(t, "BackendLauncher.swift")
	for _, required := range []string{
		"exactLoopbackURL(address)",
		`components.scheme == "http"`,
		`normalizedHost == "127.0.0.1" || normalizedHost == "::1"`,
		`guard address == expectedAddress`,
		`components.path = "/status"`,
		`forHTTPHeaderField: "Authorization"`,
		`http.statusCode == 200`,
		`http.url == url`,
		`JSONDecoder().decode(BackendStatusIdentity.self`,
		`macpowerlab.status.v1`,
		`identity.schema == expectedStatusSchema`,
		`!identity.version.trimmingCharacters`,
		`willPerformHTTPRedirection`,
		`completionHandler(nil)`,
		`URLSessionConfiguration.ephemeral`,
		`reloadIgnoringLocalCacheData`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("BackendLauncher.swift missing authenticated status guard %q", required)
		}
	}
	if strings.Contains(text, "isHealthy(") || strings.Contains(text, `"/health"`) {
		t.Fatal("BackendLauncher must not reuse a process from an unauthenticated health response")
	}
}

func TestBackendLauncherDoesNotDeleteDiscoveryFiles(t *testing.T) {
	text := readSwiftUIFile(t, "BackendLauncher.swift")
	for _, forbidden := range []string{
		"removeItem(at: tokenFile)",
		"removeItem(at: addressFile)",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("BackendLauncher must not delete server-owned discovery state: %q", forbidden)
		}
	}
}
