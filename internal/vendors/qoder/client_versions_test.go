package qoder

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestCLIClientVersionHeadersAndPayload(t *testing.T) {
	const wantVersion = "1.1.105"
	if Version != wantVersion {
		t.Fatalf("CLI version = %q, want %q", Version, wantVersion)
	}
	client := NewBearerClient(&SessionContext{
		Info: "test-info", CosyKey: "test-key",
		Identity:  AuthIdentity{Uid: "test-user"},
		MachineId: "test-machine", MachineToken: "test-token", MachineType: "test-type",
	})
	headers, err := client.buildHeaders("/api/test", "{}", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	if headers["cosy-version"] != wantVersion || headers["cosy-clienttype"] != "5" {
		t.Fatalf("unexpected CLI identity: version=%q, type=%q", headers["cosy-version"], headers["cosy-clienttype"])
	}
	parts := strings.Split(strings.TrimPrefix(headers["authorization"], "Bearer COSY."), ".")
	if len(parts) != 2 {
		t.Fatalf("unexpected bearer structure: %q", headers["authorization"])
	}
	decoded, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	if err := json.Unmarshal(decoded, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["cosyVersion"] != wantVersion || payload["ideVersion"] != "" {
		t.Fatalf("unexpected CLI payload versions: %+v", payload)
	}
	if payload["info"] != "test-info" {
		t.Fatalf("payload info = %q", payload["info"])
	}
}

func TestActivityVersionRemainsIndependentFromCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  map[string]string
		want string
	}{
		{"default", nil, "0.4.8"},
		{"blank override", map[string]string{"qoder_desktop_version": " \t "}, "0.4.8"},
		{"explicit override", map[string]string{"qoder_desktop_version": " 9.9.9 "}, "9.9.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := ResolveIdentity(nil, tc.raw, MachineIdentity{Token: "local-token", Type: "local-type"})
			headers := checkinHeaders("test-bearer", identity)
			if headers["cosy-version"] != tc.want || headers["cosy-clienttype"] != "10" {
				t.Fatalf("unexpected activity identity: version=%q, type=%q", headers["cosy-version"], headers["cosy-clienttype"])
			}
			if headers["cosy-machinetoken"] != "local-token" || headers["cosy-machinetype"] != "local-type" {
				t.Fatal("activity version selection changed the machine identity")
			}
		})
	}
}
