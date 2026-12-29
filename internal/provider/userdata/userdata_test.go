package userdata

import (
	"strings"
	"testing"
)

func TestBuildGCPStartupScript(t *testing.T) {
	out, shape, err := Build("gcp", Payload{APIURL: "https://api.example", VMToken: "vmtok123", RegionHint: "us-central1"})
	if err != nil {
		t.Fatalf("Build error = %v", err)
	}
	if shape != ShapeGCPStartupScript {
		t.Fatalf("shape = %q", shape)
	}
	s := string(out)
	for _, want := range []string{
		"#!/bin/bash",
		`SOLTI_API_URL="https://api.example"`,
		`SOLTI_VM_TOKEN="vmtok123"`,
		`SOLTI_REGION_HINT="us-central1"`,
		"/internal/vm/bootstrap",
		"metadata.google.internal/computeMetadata/v1/instance/id",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("startup-script missing %q:\n%s", want, s)
		}
	}
	// §7.2: the payload carries ONLY api url + token + region hint — no
	// cloud keys, no ssh, no inbound.
	if strings.Contains(s, "ssh") || strings.Contains(s, "22") {
		t.Fatalf("startup-script mentions ssh/port-22:\n%s", s)
	}
}

func TestBuildCloudInitShapes(t *testing.T) {
	for _, cloud := range []string{"aws", "azure"} {
		out, shape, err := Build(cloud, Payload{APIURL: "https://api.example", VMToken: "vmtok123", RegionHint: "us-east-1"})
		if err != nil {
			t.Fatalf("Build(%s) error = %v", cloud, err)
		}
		if shape != ShapeCloudInit {
			t.Fatalf("%s shape = %q", cloud, shape)
		}
		s := string(out)
		if !strings.HasPrefix(s, "#cloud-config") {
			t.Fatalf("%s user-data not cloud-init:\n%s", cloud, s)
		}
		if !strings.Contains(s, "export SOLTI_CLOUD="+cloud) {
			t.Fatalf("%s user-data missing SOLTI_CLOUD export:\n%s", cloud, s)
		}
		for _, want := range []string{"/internal/vm/bootstrap", `SOLTI_VM_TOKEN="vmtok123"`} {
			if !strings.Contains(s, want) {
				t.Fatalf("%s user-data missing %q", cloud, want)
			}
		}
	}
}

func TestBuildAWSCloudInitValidYAMLShape(t *testing.T) {
	out, _, err := Build("aws", Payload{APIURL: "https://api.example", VMToken: "tok", RegionHint: "eu-west-1"})
	if err != nil {
		t.Fatalf("Build error = %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "169.254.169.254/latest/meta-data/instance-id") {
		t.Fatal("aws identity resolution missing")
	}
	// The boot script must be embedded as an indented YAML block so the
	// document stays valid cloud-init.
	if !strings.Contains(s, "    content: |\n      export SOLTI_CLOUD=aws\n      set -eu") {
		t.Fatalf("boot script not embedded as YAML block:\n%s", s)
	}
}

func TestBuildValidation(t *testing.T) {
	if _, _, err := Build("gcp", Payload{VMToken: "t"}); err == nil {
		t.Fatal("missing APIURL accepted, want error")
	}
	if _, _, err := Build("gcp", Payload{APIURL: "https://x"}); err == nil {
		t.Fatal("missing VMToken accepted, want error")
	}
	if _, _, err := Build("kubernetes", Payload{APIURL: "a", VMToken: "b"}); err == nil {
		t.Fatal("unknown cloud accepted, want error")
	}
}

func TestNoSecretMaterialBeyondPayload(t *testing.T) {
	// The §7.2 payload must not embed registry creds, presigned URLs or
	// JWTs — those arrive via the one-time HTTPS pull response.
	out, _, err := Build("gcp", Payload{APIURL: "https://api.example", VMToken: "tok", RegionHint: "r"})
	if err != nil {
		t.Fatalf("Build error = %v", err)
	}
	s := string(out)
	for _, banned := range []string{"Bearer sk_", "presign", "docker.pkg.dev", "tunnel"} {
		if strings.Contains(s, banned) {
			t.Fatalf("startup-script contains %q beyond the §7.2 payload", banned)
		}
	}
}

func TestWorkerInstallHook(t *testing.T) {
	with := bootScript(Payload{APIURL: "https://api", VMToken: "tok", RegionHint: "r", WorkerBinariesURL: "https://bin.example"})
	if !strings.Contains(with, "installing worker binaries from https://bin.example") ||
		!strings.Contains(with, "https://bin.example/solti-harness") ||
		!strings.Contains(with, "/usr/local/bin/solti-harness") {
		t.Fatal("stock install hook missing when WorkerBinariesURL set")
	}
	without := bootScript(Payload{APIURL: "https://api", VMToken: "tok", RegionHint: "r"})
	if strings.Contains(without, "installing worker binaries") {
		t.Fatal("install hook must not render without WorkerBinariesURL")
	}
	if !strings.Contains(without, "solti-harness --bundle") {
		t.Fatal("harness exec hook must always render")
	}
}
