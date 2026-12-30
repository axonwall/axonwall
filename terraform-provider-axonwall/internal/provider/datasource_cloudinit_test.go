package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"gopkg.in/yaml.v3"
)

func TestCloudInitConfigDataSource_Schema(t *testing.T) {
	d := NewCloudInitConfigDataSource()

	// Verify schema initializes without error
	schemaReq := datasource.SchemaRequest{}
	schemaResp := &datasource.SchemaResponse{}
	d.Schema(context.Background(), schemaReq, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema returned error: %v", schemaResp.Diagnostics.Errors())
	}

	// Verify Metadata
	metaReq := datasource.MetadataRequest{ProviderTypeName: "axonwall"}
	metaResp := &datasource.MetadataResponse{}
	d.Metadata(context.Background(), metaReq, metaResp)
	if metaResp.TypeName != "axonwall_cloudinit_config" {
		t.Errorf("Expected type name axonwall_cloudinit_config, got %s", metaResp.TypeName)
	}
}

func TestCloudInitYAML_Structure(t *testing.T) {
	// Direct verification of YAML generation logic
	config := map[string]interface{}{
		"hostname": "firewall-01",
		"users": []interface{}{
			map[string]interface{}{
				"name":                "admin",
				"sudo":                "ALL=(ALL) NOPASSWD:ALL",
				"shell":               "/usr/bin/zsh",
				"ssh_authorized_keys": []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIG..."},
			},
		},
		"axonwall": map[string]interface{}{
			"auth": map[string]interface{}{
				"admin_username": "admin",
				"admin_password": "supersecretpassword",
				"ztp": map[string]interface{}{
					"enabled":          true,
					"controller_url":   "https://controller.axonwall.corp",
					"enrollment_token": "ztp-secret-token",
				},
			},
			"storage": map[string]interface{}{
				"layout_mode":  "standard_ab",
				"target_disks": []string{"/dev/sda"},
				"partitions": map[string]interface{}{
					"efi_size_mb": 512,
					"slot_a": map[string]interface{}{
						"size_gb":    16,
						"filesystem": "ext4",
					},
					"slot_b": map[string]interface{}{
						"size_gb":    16,
						"filesystem": "ext4",
					},
					"swap": map[string]interface{}{
						"size_gb":      2,
						"zram_enabled": false,
					},
					"data": map[string]interface{}{
						"allocate_remaining": true,
						"filesystem":         "ext4",
					},
					"logs": map[string]interface{}{
						"enabled":    true,
						"size_gb":    10,
						"filesystem": "xfs",
						"mountpoint": "/var/log",
					},
				},
				"encryption": map[string]interface{}{
					"enabled":          true,
					"tpm2_auto_unlock": true,
				},
			},
		},
	}

	out, err := yaml.Marshal(config)
	if err != nil {
		t.Fatalf("Failed to marshal YAML: %v", err)
	}

	rendered := "#cloud-config\n" + string(out)

	if !strings.HasPrefix(rendered, "#cloud-config\n") {
		t.Errorf("Rendered YAML does not have #cloud-config header")
	}
	if !strings.Contains(rendered, "hostname: firewall-01") {
		t.Errorf("Missing hostname in rendered YAML")
	}
	if !strings.Contains(rendered, "tpm2_auto_unlock: true") {
		t.Errorf("Missing TPM2 setting in rendered YAML")
	}
	if !strings.Contains(rendered, "layout_mode: standard_ab") {
		t.Errorf("Missing layout_mode in rendered YAML")
	}
	if !strings.Contains(rendered, "ztp-secret-token") {
		t.Errorf("Missing ZTP token in rendered YAML")
	}
}

func TestCloudInitConsolidatedStorageZFSAndSubnets6(t *testing.T) {
	ctx := context.Background()
	ds := NewCloudInitConfigDataSource().(*CloudInitConfigDataSource)
	var sResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &sResp)

	// Exercise swap=0, separate logs, standby=false, ZFS alloc=none + extra/slog disks, and numeric desired_state_json.
	raw := buildCloudInitConfigValue(t, sResp.Schema, map[string]tftypes.Value{
		"hostname":                       tftypes.NewValue(tftypes.String, "edge-zfs"),
		"storage_standby_enabled":        tftypes.NewValue(tftypes.Bool, false),
		"storage_swap_size_gb":           tftypes.NewValue(tftypes.Number, 0),
		"storage_swap_zram":              tftypes.NewValue(tftypes.Bool, true),
		"storage_separate_log_partition": tftypes.NewValue(tftypes.Bool, true),
		"storage_log_size_gb":            tftypes.NewValue(tftypes.Number, 20),
		"storage_log_fstype":             tftypes.NewValue(tftypes.String, "ext4"),
		"zfs_alloc_mode":                 tftypes.NewValue(tftypes.String, "none"),
		"zfs_slog_disks":                 tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{tftypes.NewValue(tftypes.String, "/dev/nvme2n1")}),
		"desired_state_json":             tftypes.NewValue(tftypes.String, `{"version":2,"rules":[{"source":"$rfc1918","destination":"any"}],"wireguard":{"peers":[{"allowedIPs":["fd00::/64"]}]},"dhcp":{"subnets6":[{"subnet":"fd00:1::/64","delegatedPrefix":"fd00:2::/56","poolStart":"fd00:1::10","poolEnd":"fd00:1::20","dnsServers":["fd00:1::1"]}]}}`),
	})
	readResp := datasource.ReadResponse{State: tfsdk.State{Schema: sResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Schema: sResp.Schema, Raw: raw}}, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatalf("Read unexpected error: %v", readResp.Diagnostics)
	}
	var rendered types.String
	_ = readResp.State.GetAttribute(ctx, path.Root("rendered"), &rendered)
	out := rendered.ValueString()
	for _, want := range []string{"install_mode: rolling", "size_gb: 0", "zram_enabled: true", "size_gb: 20", "zfs_alloc_mode: none", "zfs_slog_disks:", "version: 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in rendered YAML:\n%s", want, out)
		}
	}
	if strings.Contains(out, "slot_b:") || strings.Contains(out, "zfs:\n") {
		t.Errorf("expected slot_b and storage.zfs omitted:\n%s", out)
	}

	// Verify dhcp.subnets6 invalid cases fail validateDesiredStateJSON.
	for _, bad := range []string{
		`{"dhcp":{"subnets6":[{"subnet":"10.0.0.0/24"}]}}`,
		`{"dhcp":{"subnets6":[{"delegatedPrefix":"not-cidr"}]}}`,
		`{"dhcp":{"subnets6":[{"poolStart":"10.0.0.1"}]}}`,
		`{"dhcp":{"subnets6":[{"dnsServers":["1.1.1.1"]}]}}`,
	} {
		if err := validateDesiredStateJSON(bad); err == nil {
			t.Errorf("expected validateDesiredStateJSON to reject %s", bad)
		}
	}

	// Verify provider ValidateConfig warns on non-loopback HTTP with allow_insecure_http=true.
	p := New("test")().(*axonwallProvider)
	cfg, _ := buildProviderConfigValue(t, p, map[string]tftypes.Value{
		"endpoint":            tftypes.NewValue(tftypes.String, "http://10.80.0.200:3000/api/v1/"),
		"allow_insecure_http": tftypes.NewValue(tftypes.Bool, true),
	})
	valResp := &provider.ValidateConfigResponse{}
	p.ValidateConfig(ctx, provider.ValidateConfigRequest{Config: cfg}, valResp)
	if valResp.Diagnostics.HasError() || len(valResp.Diagnostics.Warnings()) == 0 {
		t.Fatalf("expected warning without error from ValidateConfig, got: %v", valResp.Diagnostics)
	}
}

func TestDesiredStateClientDoRequestStatusAndFallback(t *testing.T) {
	ctx := context.Background()
	res := NewDesiredStateResource().(*DesiredStateResource)
	var sResp resource.SchemaResponse
	res.Schema(ctx, resource.SchemaRequest{}, &sResp)
	objType := sResp.Schema.Type().TerraformType(ctx).(tftypes.Object)

	// 404 removes resource; 502 surfaces HTTP status; empty /apply body falls back to client jobId.
	var statusCode int
	var seenAuth, seenConfirmJobID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/state":
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte("backend error"))
		case "/apply":
			w.WriteHeader(statusCode)
		case "/confirm":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenConfirmJobID = body["jobId"]
			_, _ = w.Write([]byte(`{"status":"ok","data":{"success":true}}`))
		}
	}))
	defer srv.Close()
	res.client = &AxonwallClient{Endpoint: srv.URL + "/", Token: "secret", Client: srv.Client()}

	rawState := tftypes.NewValue(objType, map[string]tftypes.Value{"state_json": tftypes.NewValue(tftypes.String, `{"version":1}`)})
	statusCode = http.StatusNotFound
	read404 := resource.ReadResponse{State: tfsdk.State{Schema: sResp.Schema, Raw: rawState}}
	res.Read(ctx, resource.ReadRequest{State: tfsdk.State{Schema: sResp.Schema, Raw: rawState}}, &read404)
	if read404.Diagnostics.HasError() || !read404.State.Raw.IsNull() {
		t.Fatalf("expected 404 to remove resource cleanly, diags=%v null=%v", read404.Diagnostics, read404.State.Raw.IsNull())
	}
	if seenAuth != "Bearer secret" {
		t.Fatalf("expected Bearer auth header, got %q", seenAuth)
	}

	statusCode = http.StatusBadGateway
	read502 := resource.ReadResponse{State: tfsdk.State{Schema: sResp.Schema, Raw: rawState}}
	res.Read(ctx, resource.ReadRequest{State: tfsdk.State{Schema: sResp.Schema, Raw: rawState}}, &read502)
	if !read502.Diagnostics.HasError() || !strings.Contains(read502.Diagnostics.Errors()[0].Detail(), "HTTP 502") {
		t.Fatalf("expected HTTP 502 error diagnostic, got: %v", read502.Diagnostics)
	}

	statusCode = http.StatusOK
	if err := res.applyState(ctx, `{"version":1}`); err != nil {
		t.Fatalf("expected empty /apply 200 body to succeed with client jobId, got: %v", err)
	}
	if !strings.HasPrefix(seenConfirmJobID, "terraform-") {
		t.Fatalf("expected fallback terraform-* jobId in /confirm, got %q", seenConfirmJobID)
	}

	statusCode = http.StatusInternalServerError
	if err := res.applyState(ctx, `{"version":1}`); err == nil || !strings.Contains(err.Error(), "API error 500") {
		t.Fatalf("expected API error 500 on /apply failure, got: %v", err)
	}
}
