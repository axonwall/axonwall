package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"gopkg.in/yaml.v3"
)

var (
	_ datasource.DataSource                   = &CloudInitConfigDataSource{}
	_ datasource.DataSourceWithValidateConfig = &CloudInitConfigDataSource{}
)

type CloudInitConfigDataSource struct{}

type CloudInitConfigModel struct {
	Hostname                     types.String `tfsdk:"hostname"`
	FQDN                         types.String `tfsdk:"fqdn"`
	Timezone                     types.String `tfsdk:"timezone"`
	Edition                      types.String `tfsdk:"edition"`
	InstallMode                  types.String `tfsdk:"install_mode"`
	AllowWipeExisting            types.Bool   `tfsdk:"allow_wipe_existing"`
	StarterPacks                 types.List   `tfsdk:"starter_packs"`
	AdminUsername                types.String `tfsdk:"admin_username"`
	AdminPassword                types.String `tfsdk:"admin_password"`
	AdminPasswordHash            types.String `tfsdk:"admin_password_hash"`
	SSHAuthorizedKeys            types.List   `tfsdk:"ssh_authorized_keys"`
	ZTPEnabled                   types.Bool   `tfsdk:"ztp_enabled"`
	ZTPControllerURL             types.String `tfsdk:"ztp_controller_url"`
	ZTPEnrollmentToken           types.String `tfsdk:"ztp_enrollment_token"`
	StorageLayoutMode            types.String `tfsdk:"storage_layout_mode"`
	StorageTargetDisks           types.List   `tfsdk:"storage_target_disks"`
	StorageEFISizeMB             types.Int64  `tfsdk:"storage_efi_size_mb"`
	StorageRootSizeGB            types.Int64  `tfsdk:"storage_root_size_gb"`
	StorageRootFstype            types.String `tfsdk:"storage_root_fstype"`
	StorageStandbyEnabled        types.Bool   `tfsdk:"storage_standby_enabled"`
	StorageSwapSizeGB            types.Int64  `tfsdk:"storage_swap_size_gb"`
	StorageSwapZRAM              types.Bool   `tfsdk:"storage_swap_zram"`
	StorageDataSizeGB            types.Int64  `tfsdk:"storage_data_size_gb"`
	StorageDataFstype            types.String `tfsdk:"storage_data_fstype"`
	StorageDataAllocateRemaining types.Bool   `tfsdk:"storage_data_allocate_remaining"`
	StorageSeparateLogPartition  types.Bool   `tfsdk:"storage_separate_log_partition"`
	StorageLogSizeGB             types.Int64  `tfsdk:"storage_log_size_gb"`
	StorageLogFstype             types.String `tfsdk:"storage_log_fstype"`
	StorageEncryptionEnabled     types.Bool   `tfsdk:"storage_encryption_enabled"`
	StorageEncryptionPassphrase  types.String `tfsdk:"storage_encryption_passphrase"`
	StorageTPM2AutoUnlock        types.Bool   `tfsdk:"storage_tpm2_auto_unlock"`
	StorageSystemRAIDEnabled     types.Bool   `tfsdk:"storage_system_raid_enabled"`
	ZFSAllocMode                 types.String `tfsdk:"zfs_alloc_mode"`
	ZFSSizeGB                    types.Int64  `tfsdk:"zfs_size_gb"`
	ZFSRaidTopology              types.String `tfsdk:"zfs_raid_topology"`
	ZFSExtraDisks                types.List   `tfsdk:"zfs_extra_disks"`
	ZFSSlogDisks                 types.List   `tfsdk:"zfs_slog_disks"`
	ZFSL2arcDisks                types.List   `tfsdk:"zfs_l2arc_disks"`
	ZFSSpareDisks                types.List   `tfsdk:"zfs_spare_disks"`
	DesiredStateJSON             types.String `tfsdk:"desired_state_json"`
	Rendered                     types.String `tfsdk:"rendered"`
}

type int64RangeValidator struct {
	min int64
	max int64
}

func (v int64RangeValidator) Description(ctx context.Context) string {
	if v.max == math.MaxInt64 {
		return fmt.Sprintf("value must be >= %d", v.min)
	}
	return fmt.Sprintf("value must be between %d and %d", v.min, v.max)
}

func (v int64RangeValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v int64RangeValidator) ValidateInt64(ctx context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	val := req.ConfigValue.ValueInt64()
	if val < v.min || val > v.max {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid numeric value",
			fmt.Sprintf("%s (got %d).", v.Description(ctx), val),
		)
	}
}

type stringOneOfValidator struct {
	allowed []string
}

func (v stringOneOfValidator) Description(ctx context.Context) string {
	return fmt.Sprintf("value must be one of: %s", strings.Join(v.allowed, ", "))
}

func (v stringOneOfValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v stringOneOfValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	val := req.ConfigValue.ValueString()
	if val == "" {
		return
	}
	if !slices.Contains(v.allowed, val) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid attribute value",
			fmt.Sprintf("%s (got %q).", v.Description(ctx), val),
		)
	}
}

var (
	rfc1123HostnameRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	rfc1123FQDNRegex     = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)
	ianaTimezoneRegex    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]{0,63}(/[A-Za-z0-9_+-]{1,64}){0,3}$`)
	linuxUsernameRegex   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,31}$`)
	starterPackRegex     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	openSSHPubKeyRegex   = regexp.MustCompile(`^(ssh-(rsa|ed25519)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com)\s+[A-Za-z0-9+/]{16,}={0,2}(\s+[^\r\n\x00]*)?$`)
	devDiskPathRegex     = regexp.MustCompile(`^/dev/[a-zA-Z0-9_][a-zA-Z0-9._:-]*(/[a-zA-Z0-9_][a-zA-Z0-9._:-]*)*$`)
	aliasEndpointRegex   = regexp.MustCompile(`^\$[a-zA-Z0-9_-]+$`)

	passwordHashPatterns = []*regexp.Regexp{
		regexp.MustCompile(`^\$6\$(rounds=[0-9]+\$)?[A-Za-z0-9./]{1,64}\$[A-Za-z0-9./]{4,}$`),
		regexp.MustCompile(`^\$5\$(rounds=[0-9]+\$)?[A-Za-z0-9./]{1,64}\$[A-Za-z0-9./]{4,}$`),
		regexp.MustCompile(`^\$y\$[A-Za-z0-9./]{1,32}\$[A-Za-z0-9./]{1,64}\$[A-Za-z0-9./]{4,}$`),
		regexp.MustCompile(`^\$2[aby]\$(0[4-9]|[12][0-9]|3[01])\$[A-Za-z0-9./]{22,}$`),
		regexp.MustCompile(`^\$argon2(id|i|d)\$v=[0-9]+\$m=[0-9]+,t=[0-9]+,p=[0-9]+\$[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+$`),
		regexp.MustCompile(`^scrypt\$[0-9a-fA-F]{16,128}\$[0-9a-fA-F]{32,256}$`),
	}
)

const passwordHashDesc = "value must be a supported Linux crypt ($6$, $5$, $y$, $2a$/$2b$/$2y$, $argon2id$) or Axonwall scrypt$ password hash"

type stringFuncValidator struct {
	description string
	summary     string
	check       func(string) error
}

func (v stringFuncValidator) Description(context.Context) string         { return v.description }
func (v stringFuncValidator) MarkdownDescription(context.Context) string { return v.description }

func (v stringFuncValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if val := req.ConfigValue.ValueString(); val != "" {
		if err := v.check(val); err != nil {
			resp.Diagnostics.AddAttributeError(req.Path, v.summary, err.Error())
		}
	}
}

func regexValidator(pattern *regexp.Regexp, maxLen int, disallow []string, summary, description string) validator.String {
	return stringFuncValidator{
		description: description,
		summary:     summary,
		check: func(val string) error {
			if strings.ContainsAny(val, "\r\n\x00") {
				return fmt.Errorf("Value must not contain newlines or null bytes.")
			}
			if maxLen > 0 && len(val) > maxLen {
				return fmt.Errorf("%s (length %d exceeds max %d).", description, len(val), maxLen)
			}
			for _, bad := range disallow {
				if strings.Contains(val, bad) {
					return fmt.Errorf("%s (disallowed sequence %q).", description, bad)
				}
			}
			if !pattern.MatchString(val) {
				return fmt.Errorf("%s (got %q).", description, val)
			}
			return nil
		},
	}
}

func noControlCharsValidator(description string, rejectWhitespaceOnly bool) validator.String {
	return stringFuncValidator{
		description: description,
		summary:     "Invalid attribute value",
		check: func(val string) error {
			if strings.ContainsAny(val, "\r\n\x00") {
				return fmt.Errorf("%s (cannot contain newlines or null bytes).", description)
			}
			if rejectWhitespaceOnly && strings.TrimSpace(val) == "" {
				return fmt.Errorf("%s (cannot be whitespace-only).", description)
			}
			return nil
		},
	}
}

func validatePasswordHash(val string) error {
	if strings.ContainsAny(val, "\r\n\x00 \t:") {
		return fmt.Errorf("Password hash cannot contain whitespace, colons, newlines, or null bytes.")
	}
	for _, pat := range passwordHashPatterns {
		if pat.MatchString(val) {
			return nil
		}
	}
	return fmt.Errorf("%s.", passwordHashDesc)
}

type listStringsValidator struct {
	elem        validator.String
	rejectEmpty bool
}

func (v listStringsValidator) Description(ctx context.Context) string {
	return v.elem.Description(ctx)
}

func (v listStringsValidator) MarkdownDescription(ctx context.Context) string {
	return v.elem.MarkdownDescription(ctx)
}

func (v listStringsValidator) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for i, elem := range req.ConfigValue.Elements() {
		strVal, ok := elem.(types.String)
		if !ok || strVal.IsNull() || strVal.IsUnknown() {
			continue
		}
		elemPath := req.Path.AtListIndex(i)
		if v.rejectEmpty && strings.TrimSpace(strVal.ValueString()) == "" {
			resp.Diagnostics.AddAttributeError(elemPath, "Invalid empty list entry", "List elements must not be empty or whitespace-only.")
			continue
		}
		var elemResp validator.StringResponse
		v.elem.ValidateString(ctx, validator.StringRequest{
			Path:        elemPath,
			ConfigValue: strVal,
		}, &elemResp)
		resp.Diagnostics.Append(elemResp.Diagnostics...)
	}
}

type ipOrCIDRValidator struct {
	allowIPv4 bool
	allowIPv6 bool
	allowIP   bool
	allowCIDR bool
}

func (v ipOrCIDRValidator) Description(ctx context.Context) string {
	return "value must be a valid IP address or CIDR"
}

func (v ipOrCIDRValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v ipOrCIDRValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	val := req.ConfigValue.ValueString()
	if val == "" {
		return
	}
	if !v.matches(val) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid IP/CIDR value", fmt.Sprintf("%s (got %q).", v.Description(ctx), val))
	}
}

func (v ipOrCIDRValidator) matches(val string) bool {
	if strings.ContainsAny(val, "\r\n\x00 \t") {
		return false
	}
	if v.allowIP {
		if ip := net.ParseIP(val); ip != nil {
			if (ip.To4() != nil && v.allowIPv4) || (ip.To4() == nil && v.allowIPv6) {
				return true
			}
		}
	}
	if v.allowCIDR {
		if ip, _, err := net.ParseCIDR(val); err == nil && ip != nil {
			if (ip.To4() != nil && v.allowIPv4) || (ip.To4() == nil && v.allowIPv6) {
				return true
			}
		}
	}
	return false
}

var (
	validIPv4        = ipOrCIDRValidator{allowIPv4: true, allowIP: true}
	validIPv6        = ipOrCIDRValidator{allowIPv6: true, allowIP: true}
	validIPv4CIDR    = ipOrCIDRValidator{allowIPv4: true, allowCIDR: true}
	validIPv6CIDR    = ipOrCIDRValidator{allowIPv6: true, allowCIDR: true}
	validIPv4OrCIDR  = ipOrCIDRValidator{allowIPv4: true, allowIP: true, allowCIDR: true}
	validIPv6OrCIDR  = ipOrCIDRValidator{allowIPv6: true, allowIP: true, allowCIDR: true}
	validAnyIP       = ipOrCIDRValidator{allowIPv4: true, allowIPv6: true, allowIP: true}
	validAnyCIDR     = ipOrCIDRValidator{allowIPv4: true, allowIPv6: true, allowCIDR: true}
	validAnyIPOrCIDR = ipOrCIDRValidator{allowIPv4: true, allowIPv6: true, allowIP: true, allowCIDR: true}
	fsTypeValidators = []validator.String{stringOneOfValidator{allowed: []string{"ext4", "xfs", "btrfs"}}}
)

func isValidFirewallEndpoint(s string) bool {
	return s == "any" || s == "wan_ip" || s == "lan_net" || s == "self" ||
		aliasEndpointRegex.MatchString(s) || validAnyIPOrCIDR.matches(s)
}

type jsonFieldCheck struct {
	key    string
	label  string
	valid  func(string) bool
	isList bool
}

func checkJSONStringSlice(prefix string, raw interface{}, label string, valid func(string) bool) error {
	list, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	for i, item := range list {
		if s, ok := item.(string); ok && s != "" && !valid(s) {
			return fmt.Errorf("%s[%d] %q is not a valid %s", prefix, i, s, label)
		}
	}
	return nil
}

func checkJSONObjectList(prefix string, raw interface{}, checks ...jsonFieldCheck) error {
	list, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	for i, item := range list {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		for _, c := range checks {
			fieldPath := fmt.Sprintf("%s[%d].%s", prefix, i, c.key)
			if c.isList {
				if err := checkJSONStringSlice(fieldPath, m[c.key], c.label, c.valid); err != nil {
					return err
				}
			} else if s, ok := m[c.key].(string); ok && s != "" && !c.valid(s) {
				return fmt.Errorf("%s %q is not a valid %s", fieldPath, s, c.label)
			}
		}
	}
	return nil
}

func validateDesiredStateJSON(raw string) error {
	decoded, err := decodeJSONWithNumbers(raw)
	if err != nil {
		return fmt.Errorf("failed to parse JSON: %w", err)
	}
	obj, ok := decoded.(map[string]interface{})
	if !ok || obj == nil {
		return fmt.Errorf("desired_state_json must be a JSON object")
	}

	if sysMap, ok := obj["system"].(map[string]interface{}); ok {
		if h, ok := sysMap["hostname"].(string); ok && h != "" && !rfc1123HostnameRegex.MatchString(h) {
			return fmt.Errorf("system.hostname %q is not a valid RFC 1123 hostname", h)
		}
		if err := checkJSONStringSlice("system.dnsServers", sysMap["dnsServers"], "IP address", validAnyIP.matches); err != nil {
			return err
		}
	}

	if err := checkJSONObjectList("interfaces", obj["interfaces"],
		jsonFieldCheck{"ipv4Address", "IPv4 address or CIDR", validIPv4OrCIDR.matches, false},
		jsonFieldCheck{"ipv4Gateway", "IPv4 address", validIPv4.matches, false},
		jsonFieldCheck{"ipv6Address", "IPv6 address or CIDR", validIPv6OrCIDR.matches, false},
		jsonFieldCheck{"ipv6Gateway", "IPv6 address", validIPv6.matches, false},
	); err != nil {
		return err
	}
	if err := checkJSONObjectList("routes", obj["routes"],
		jsonFieldCheck{"network", "CIDR", validAnyCIDR.matches, false},
		jsonFieldCheck{"destination", "CIDR", validAnyCIDR.matches, false},
		jsonFieldCheck{"gateway", "IP address", validAnyIP.matches, false},
	); err != nil {
		return err
	}
	if err := checkJSONObjectList("gateways", obj["gateways"],
		jsonFieldCheck{"gatewayIp", "IP address", validAnyIP.matches, false},
		jsonFieldCheck{"monitorIp", "IP address", validAnyIP.matches, false},
	); err != nil {
		return err
	}
	if err := checkJSONObjectList("rules", obj["rules"],
		jsonFieldCheck{"source", "firewall endpoint (IP, CIDR, keyword, or $alias)", isValidFirewallEndpoint, false},
		jsonFieldCheck{"destination", "firewall endpoint (IP, CIDR, keyword, or $alias)", isValidFirewallEndpoint, false},
	); err != nil {
		return err
	}

	if wg, ok := obj["wireguard"].(map[string]interface{}); ok {
		if addr, ok := wg["address"].(string); ok && addr != "" {
			for _, part := range strings.Split(addr, ",") {
				if p := strings.TrimSpace(part); p == "" || !validAnyIPOrCIDR.matches(p) {
					return fmt.Errorf("wireguard.address %q contains invalid IP/CIDR %q", addr, p)
				}
			}
		}
		if err := checkJSONObjectList("wireguard.peers", wg["peers"],
			jsonFieldCheck{"allowedIps", "IP/CIDR", validAnyIPOrCIDR.matches, true},
			jsonFieldCheck{"allowedIPs", "IP/CIDR", validAnyIPOrCIDR.matches, true},
		); err != nil {
			return err
		}
	}

	if dhcp, ok := obj["dhcp"].(map[string]interface{}); ok {
		if err := checkJSONObjectList("dhcp.subnets", dhcp["subnets"],
			jsonFieldCheck{"subnet", "IPv4 CIDR", validIPv4CIDR.matches, false},
			jsonFieldCheck{"poolStart", "IPv4 address", validIPv4.matches, false},
			jsonFieldCheck{"poolEnd", "IPv4 address", validIPv4.matches, false},
			jsonFieldCheck{"routers", "IPv4 address", validIPv4.matches, true},
			jsonFieldCheck{"dnsServers", "IPv4 address", validIPv4.matches, true},
		); err != nil {
			return err
		}
		if err := checkJSONObjectList("dhcp.subnets6", dhcp["subnets6"],
			jsonFieldCheck{"subnet", "IPv6 CIDR", validIPv6CIDR.matches, false},
			jsonFieldCheck{"delegatedPrefix", "IPv6 CIDR", validIPv6CIDR.matches, false},
			jsonFieldCheck{"poolStart", "IPv6 address", validIPv6.matches, false},
			jsonFieldCheck{"poolEnd", "IPv6 address", validIPv6.matches, false},
			jsonFieldCheck{"dnsServers", "IPv6 address", validIPv6.matches, true},
		); err != nil {
			return err
		}
	}

	return nil
}

func devDiskValidators() []validator.List {
	return []validator.List{
		listStringsValidator{
			rejectEmpty: true,
			elem: regexValidator(
				devDiskPathRegex, 256, []string{".."},
				"Invalid block device path",
				"disk path must be a /dev/... device path without '..' traversal",
			),
		},
	}
}

func NewCloudInitConfigDataSource() datasource.DataSource {
	return &CloudInitConfigDataSource{}
}

func (d *CloudInitConfigDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cloudinit_config"
}

func (d *CloudInitConfigDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Renders standard #cloud-config YAML for unattended Axonwall appliance provisioning across bare-metal ISO and cloud VM (QCOW2) deployments.",
		Attributes: map[string]schema.Attribute{
			"hostname": schema.StringAttribute{
				MarkdownDescription: "Appliance system hostname.",
				Optional:            true,
				Validators: []validator.String{
					regexValidator(rfc1123HostnameRegex, 63, nil, "Invalid hostname",
						"hostname must follow RFC 1123 label format (1-63 alphanumeric or hyphen characters, starting and ending with alphanumeric)"),
				},
			},
			"fqdn": schema.StringAttribute{
				MarkdownDescription: "Fully qualified domain name.",
				Optional:            true,
				Validators: []validator.String{
					regexValidator(rfc1123FQDNRegex, 253, nil, "Invalid FQDN",
						"fqdn must be a valid RFC 1123 domain name (dot-separated labels, max 253 characters)"),
				},
			},
			"timezone": schema.StringAttribute{
				MarkdownDescription: "Timezone identifier (e.g. UTC, America/New_York).",
				Optional:            true,
				Validators: []validator.String{
					regexValidator(ianaTimezoneRegex, 128, []string{".."}, "Invalid timezone",
						"timezone must be a valid IANA timezone identifier (e.g. UTC or America/New_York)"),
				},
			},
			"edition": schema.StringAttribute{
				MarkdownDescription: "Appliance edition ('axonwall', 'minimal', 'vault', 'beaver', or 'k3s-storage'). Defaults to 'axonwall'.",
				Optional:            true,
				Validators:          []validator.String{stringOneOfValidator{allowed: []string{"axonwall", "minimal", "vault", "k3s-storage"}}},
			},
			"install_mode": schema.StringAttribute{
				MarkdownDescription: "Bare-metal installer mode ('ab', 'zbm', 'btrfs', or 'rolling'). Derived from storage_layout_mode if omitted.",
				Optional:            true,
				Validators:          []validator.String{stringOneOfValidator{allowed: []string{"ab", "zbm", "btrfs", "rolling"}}},
			},
			"allow_wipe_existing": schema.BoolAttribute{
				MarkdownDescription: "Explicitly authorize axonwall-install --unattended to overwrite a non-empty target disk.",
				Optional:            true,
			},
			"starter_packs": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Starter packs to enable during unattended provisioning (e.g. ['enterprise-ngfw', 'edge-branch']).",
				Optional:            true,
				Validators: []validator.List{
					listStringsValidator{
						rejectEmpty: true,
						elem: regexValidator(starterPackRegex, 64, nil, "Invalid starter pack identifier",
							"starter pack name must match [a-z0-9][a-z0-9_-]{0,63}"),
					},
				},
			},
			"admin_username": schema.StringAttribute{
				MarkdownDescription: "Local administrator username (defaults to 'admin').",
				Optional:            true,
				Validators: []validator.String{
					regexValidator(linuxUsernameRegex, 32, nil, "Invalid administrator username",
						"admin_username must be a valid Linux username matching ^[a-zA-Z_][a-zA-Z0-9_-]{0,31}$"),
				},
			},
			"admin_password": schema.StringAttribute{
				MarkdownDescription: "Deprecated: cleartext administrator password for console/web access. Prefer admin_password_hash.",
				DeprecationMessage:  "Prefer admin_password_hash over plaintext admin_password so cleartext passwords are not stored in Terraform state or #cloud-config user-data.",
				Optional:            true,
				Sensitive:           true,
				Validators:          []validator.String{noControlCharsValidator("admin_password must be a single-line string without control characters", false)},
			},
			"admin_password_hash": schema.StringAttribute{
				MarkdownDescription: "Pre-computed password hash (SHA-512 crypt, yescrypt, bcrypt, argon2, or Axonwall scrypt) for administrator account.",
				Optional:            true,
				Sensitive:           true,
				Validators:          []validator.String{stringFuncValidator{description: passwordHashDesc, summary: "Invalid password hash format", check: validatePasswordHash}},
			},
			"ssh_authorized_keys": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "List of SSH public keys authorized for administrator and root access.",
				Optional:            true,
				Validators: []validator.List{
					listStringsValidator{
						rejectEmpty: true,
						elem: regexValidator(openSSHPubKeyRegex, 16384, nil, "Invalid SSH public key",
							"SSH authorized key must be a valid OpenSSH public key (ssh-ed25519, ssh-rsa, ecdsa-sha2-nistp256/384/521, or sk-*@openssh.com) without authorized_keys options"),
					},
				},
			},
			"ztp_enabled": schema.BoolAttribute{
				MarkdownDescription: "Enable Zero-Touch Provisioning (ZTP) to central Axonwall Controller.",
				Optional:            true,
			},
			"ztp_controller_url": schema.StringAttribute{
				MarkdownDescription: "Central Controller API URL (e.g. https://ctrl.axonwall.corp).",
				Optional:            true,
				Validators: []validator.String{
					stringFuncValidator{
						description: "value must be a valid http:// or https:// URL with a non-empty host and no embedded credentials",
						summary:     "Invalid controller URL",
						check:       func(v string) error { _, err := parseHTTPURL(v); return err },
					},
				},
			},
			"ztp_enrollment_token": schema.StringAttribute{
				MarkdownDescription: "One-time enrollment secret or pre-shared key for ZTP registration.",
				Optional:            true,
				Sensitive:           true,
				Validators:          []validator.String{noControlCharsValidator("ztp_enrollment_token must be a non-blank single-line token without control characters", true)},
			},
			"storage_layout_mode": schema.StringAttribute{
				MarkdownDescription: "Partition layout mode: 'standard_ab', 'compact_ab', 'single_root', or 'custom'. Defaults to 'standard_ab'.",
				Optional:            true,
				Validators:          []validator.String{stringOneOfValidator{allowed: []string{"standard_ab", "compact_ab", "single_root", "custom"}}},
			},
			"storage_target_disks": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Target disk devices (e.g. ['/dev/sda', '/dev/sdb']). Defaults to ['/dev/sda'].",
				Optional:            true,
				Validators:          devDiskValidators(),
			},
			"storage_efi_size_mb": schema.Int64Attribute{
				MarkdownDescription: "Size of EFI System Partition in megabytes (128-4096). Defaults to 512.",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 128, max: 4096}},
			},
			"storage_root_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Size of each root slot in gigabytes (>= 4). Defaults to 16.",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 4, max: math.MaxInt64}},
			},
			"storage_root_fstype": schema.StringAttribute{
				MarkdownDescription: "Filesystem type for root partition ('ext4', 'xfs', or 'btrfs'). Defaults to 'ext4'.",
				Optional:            true,
				Validators:          fsTypeValidators,
			},
			"storage_standby_enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether Slot B standby root is allocated. Defaults to true.",
				Optional:            true,
			},
			"storage_swap_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Swap partition size in gigabytes (>= 0). Defaults to 2.",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 0, max: math.MaxInt64}},
			},
			"storage_swap_zram": schema.BoolAttribute{
				MarkdownDescription: "Enable zram swap compression instead of or in addition to disk swap.",
				Optional:            true,
			},
			"storage_data_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Data partition size (/var/lib/axonwall) in gigabytes (>= 2).",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 2, max: math.MaxInt64}},
			},
			"storage_data_fstype": schema.StringAttribute{
				MarkdownDescription: "Filesystem type for data partition ('ext4', 'xfs', or 'btrfs'). Defaults to 'ext4'.",
				Optional:            true,
				Validators:          fsTypeValidators,
			},
			"storage_data_allocate_remaining": schema.BoolAttribute{
				MarkdownDescription: "Allocate all remaining disk capacity to data partition. Defaults to true.",
				Optional:            true,
			},
			"storage_separate_log_partition": schema.BoolAttribute{
				MarkdownDescription: "Allocate dedicated /var/log partition to prevent log floods from impacting data.",
				Optional:            true,
			},
			"storage_log_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Size of /var/log partition in gigabytes (>= 2). Defaults to 10.",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 2, max: math.MaxInt64}},
			},
			"storage_log_fstype": schema.StringAttribute{
				MarkdownDescription: "Filesystem type for /var/log ('xfs', 'ext4', or 'btrfs'). Defaults to 'xfs'.",
				Optional:            true,
				Validators:          fsTypeValidators,
			},
			"storage_encryption_enabled": schema.BoolAttribute{
				MarkdownDescription: "Enable LUKS2 volume encryption on persistent data partition.",
				Optional:            true,
			},
			"storage_encryption_passphrase": schema.StringAttribute{
				MarkdownDescription: "Optional manual passphrase for LUKS2 volume unlock.",
				Optional:            true,
				Sensitive:           true,
				Validators:          []validator.String{noControlCharsValidator("storage_encryption_passphrase must be a single-line string without control characters", false)},
			},
			"storage_tpm2_auto_unlock": schema.BoolAttribute{
				MarkdownDescription: "Enroll TPM2 chip (PCRs 0,2,7) via systemd-cryptenroll for hardware auto-unlock.",
				Optional:            true,
			},
			"storage_system_raid_enabled": schema.BoolAttribute{
				MarkdownDescription: "Enable RAID-1 mirroring across target disks for system and data.",
				Optional:            true,
			},
			"zfs_alloc_mode": schema.StringAttribute{
				MarkdownDescription: "ZFS tank allocation mode ('remainder', 'split', 'custom', or 'none').",
				Optional:            true,
				Validators:          []validator.String{stringOneOfValidator{allowed: []string{"remainder", "split", "custom", "none"}}},
			},
			"zfs_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Explicit ZFS pool size in gigabytes when zfs_alloc_mode is 'custom' (>= 1).",
				Optional:            true,
				Validators:          []validator.Int64{int64RangeValidator{min: 1, max: math.MaxInt64}},
			},
			"zfs_raid_topology": schema.StringAttribute{
				MarkdownDescription: "ZFS vdev topology ('auto', 'stripe', 'mirror', 'raidz1', 'raidz2', 'raidz3', 'draid1', 'draid2').",
				Optional:            true,
				Validators:          []validator.String{stringOneOfValidator{allowed: []string{"auto", "stripe", "mirror", "raidz1", "raidz2", "raidz3", "draid1", "draid2"}}},
			},
			"zfs_extra_disks": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Dedicated ZFS data disks for tank.",
				Optional:            true,
				Validators:          devDiskValidators(),
			},
			"zfs_slog_disks": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Dedicated ZFS SLOG (ZIL) disks.",
				Optional:            true,
				Validators:          devDiskValidators(),
			},
			"zfs_l2arc_disks": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Dedicated ZFS L2ARC cache disks.",
				Optional:            true,
				Validators:          devDiskValidators(),
			},
			"zfs_spare_disks": schema.ListAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Dedicated ZFS hot-spare disks.",
				Optional:            true,
				Validators:          devDiskValidators(),
			},
			"desired_state_json": schema.StringAttribute{
				MarkdownDescription: "Declarative DesiredState JSON payload containing firewall rules, interfaces, wireguard, etc.",
				Optional:            true,
				Sensitive:           true,
				Validators: []validator.String{
					stringFuncValidator{
						description: "value must be a valid DesiredState JSON object with well-formed hostnames, IPs, and CIDRs",
						summary:     "Invalid desired_state_json",
						check:       validateDesiredStateJSON,
					},
				},
			},
			"rendered": schema.StringAttribute{
				MarkdownDescription: "Rendered #cloud-config YAML document.",
				Computed:            true,
				Sensitive:           true,
			},
		},
	}
}

func strValue(v types.String) string {
	if v.IsNull() || v.IsUnknown() {
		return ""
	}
	return v.ValueString()
}

func trimValue(v types.String) string { return strings.TrimSpace(strValue(v)) }

func boolOr(v types.Bool, def bool) bool {
	if v.IsNull() || v.IsUnknown() {
		return def
	}
	return v.ValueBool()
}

func posInt64Or(v types.Int64, def int64) int64 {
	if !v.IsNull() && !v.IsUnknown() && v.ValueInt64() > 0 {
		return v.ValueInt64()
	}
	return def
}

func addCloudInitWarnings(data CloudInitConfigModel, diags *diag.Diagnostics) {
	if strValue(data.AdminPassword) != "" {
		if strValue(data.AdminPasswordHash) != "" {
			diags.AddAttributeWarning(
				path.Root("admin_password"),
				"Redundant plaintext admin_password ignored",
				"Both admin_password_hash and deprecated plaintext admin_password are set; admin_password_hash takes precedence and plaintext admin_password will be omitted from rendered #cloud-config.",
			)
		} else {
			diags.AddAttributeWarning(
				path.Root("admin_password"),
				"Prefer admin_password_hash over plaintext admin_password",
				"Plaintext admin_password embeds cleartext credentials in Terraform state and #cloud-config user-data; configure admin_password_hash instead.",
			)
		}
	}

	if strValue(data.StorageEncryptionPassphrase) != "" && !data.StorageEncryptionEnabled.IsUnknown() && !boolOr(data.StorageEncryptionEnabled, false) {
		diags.AddAttributeWarning(
			path.Root("storage_encryption_passphrase"),
			"LUKS passphrase configured without encryption enabled",
			"storage_encryption_passphrase is ignored unless storage_encryption_enabled is true.",
		)
	}

	if rawURL := trimValue(data.ZTPControllerURL); rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil && strings.EqualFold(u.Scheme, "http") && !isLoopbackHost(u.Hostname()) {
			diags.AddAttributeWarning(
				path.Root("ztp_controller_url"),
				"Plaintext HTTP ZTP controller URL",
				fmt.Sprintf("ztp_controller_url %q uses unencrypted http:// on a non-loopback host; prefer https:// to protect enrollment credentials in transit.", rawURL),
			)
		}
	}
}

func (d *CloudInitConfigDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var data CloudInitConfigModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	addCloudInitWarnings(data, &resp.Diagnostics)
}

func (d *CloudInitConfigDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data CloudInitConfigModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	addCloudInitWarnings(data, &resp.Diagnostics)

	readList := func(listVal types.List) []string {
		if listVal.IsNull() || listVal.IsUnknown() {
			return nil
		}
		var out []string
		resp.Diagnostics.Append(listVal.ElementsAs(ctx, &out, false)...)
		return out
	}

	sshKeys := readList(data.SSHAuthorizedKeys)
	starterPacks := readList(data.StarterPacks)
	targetDisks := readList(data.StorageTargetDisks)
	zfsExtra := readList(data.ZFSExtraDisks)
	zfsSlog := readList(data.ZFSSlogDisks)
	zfsL2arc := readList(data.ZFSL2arcDisks)
	zfsSpare := readList(data.ZFSSpareDisks)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(targetDisks) == 0 {
		targetDisks = []string{"/dev/sda"}
	}

	cloudConfig := make(map[string]interface{})
	if v := strValue(data.Hostname); v != "" {
		cloudConfig["hostname"] = v
	}
	if v := strValue(data.FQDN); v != "" {
		cloudConfig["fqdn"] = v
	}
	if v := strValue(data.Timezone); v != "" {
		cloudConfig["timezone"] = v
	}

	adminUser := cmp.Or(strValue(data.AdminUsername), "admin")
	pwHash := strValue(data.AdminPasswordHash)
	userEntry := map[string]interface{}{
		"name":  adminUser,
		"gecos": "Axonwall Administrator",
		"sudo":  "ALL=(ALL) NOPASSWD:ALL",
		"shell": "/usr/bin/zsh",
	}
	if len(sshKeys) > 0 {
		userEntry["ssh_authorized_keys"] = sshKeys
	}
	if strings.HasPrefix(pwHash, "$") {
		userEntry["passwd"] = pwHash
		userEntry["lock_passwd"] = false
	}
	cloudConfig["users"] = []interface{}{userEntry}

	axonwallMap := make(map[string]interface{})
	authMap := map[string]interface{}{"admin_username": adminUser}
	if pwHash != "" {
		authMap["admin_password_hash"] = pwHash
	} else if plain := strValue(data.AdminPassword); plain != "" {
		authMap["admin_password"] = plain
	}
	if boolOr(data.ZTPEnabled, false) {
		ztpMap := map[string]interface{}{"enabled": true}
		if ztpURL := trimValue(data.ZTPControllerURL); ztpURL != "" {
			ztpMap["controller_url"] = ztpURL
			axonwallMap["hub_url"] = ztpURL
		}
		if ztpTok := trimValue(data.ZTPEnrollmentToken); ztpTok != "" {
			ztpMap["enrollment_token"] = ztpTok
		}
		authMap["ztp"] = ztpMap
	}
	axonwallMap["auth"] = authMap

	if ed := trimValue(data.Edition); ed != "" {
		axonwallMap["edition"] = ed
	}
	if len(starterPacks) > 0 {
		axonwallMap["starter_packs"] = starterPacks
	}

	axonwallMap["storage"] = buildCloudInitStorage(data, cloudConfig, targetDisks, zfsExtra, zfsSlog, zfsL2arc, zfsSpare)

	// Desired State injection (use json.Unmarshal so numbers stay numeric in YAML).
	if rawDS := strValue(data.DesiredStateJSON); rawDS != "" {
		if err := validateDesiredStateJSON(rawDS); err != nil {
			resp.Diagnostics.AddError("Invalid desired_state_json", err.Error())
			return
		}
		var desiredStateObj map[string]interface{}
		if err := json.Unmarshal([]byte(rawDS), &desiredStateObj); err != nil {
			resp.Diagnostics.AddError("Invalid desired_state_json", fmt.Sprintf("Failed to parse JSON: %s", err))
			return
		}
		axonwallMap["desired_state"] = desiredStateObj
	}

	cloudConfig["axonwall"] = axonwallMap

	yamlBytes, err := yaml.Marshal(cloudConfig)
	if err != nil {
		resp.Diagnostics.AddError("Error generating cloud-config YAML", err.Error())
		return
	}
	data.Rendered = types.StringValue("#cloud-config\n" + string(yamlBytes))
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func buildCloudInitStorage(
	data CloudInitConfigModel,
	cloudConfig map[string]interface{},
	targetDisks, zfsExtra, zfsSlog, zfsL2arc, zfsSpare []string,
) map[string]interface{} {
	layoutMode := cmp.Or(strValue(data.StorageLayoutMode), "standard_ab")
	rootSizeGB := posInt64Or(data.StorageRootSizeGB, 16)
	rootFstype := cmp.Or(strValue(data.StorageRootFstype), "ext4")
	swapSizeGB := int64(2)
	if !data.StorageSwapSizeGB.IsNull() && !data.StorageSwapSizeGB.IsUnknown() && data.StorageSwapSizeGB.ValueInt64() >= 0 {
		swapSizeGB = data.StorageSwapSizeGB.ValueInt64()
	}

	dataMap := map[string]interface{}{
		"allocate_remaining": boolOr(data.StorageDataAllocateRemaining, true),
		"filesystem":         cmp.Or(strValue(data.StorageDataFstype), "ext4"),
	}
	if sz := posInt64Or(data.StorageDataSizeGB, 0); sz > 0 {
		dataMap["size_gb"] = sz
	}

	logsMap := map[string]interface{}{
		"enabled":    false,
		"size_gb":    10,
		"filesystem": "xfs",
		"mountpoint": "/var/log",
	}
	if boolOr(data.StorageSeparateLogPartition, false) {
		logsMap["enabled"] = true
		if sz := posInt64Or(data.StorageLogSizeGB, 0); sz > 0 {
			logsMap["size_gb"] = sz
		}
		if fs := strValue(data.StorageLogFstype); fs != "" {
			logsMap["filesystem"] = fs
		}
	}

	standbyEnabled := boolOr(data.StorageStandbyEnabled, layoutMode != "single_root")
	partitionsMap := map[string]interface{}{
		"efi_size_mb": posInt64Or(data.StorageEFISizeMB, 512),
		"slot_a":      map[string]interface{}{"size_gb": rootSizeGB, "filesystem": rootFstype},
		"swap":        map[string]interface{}{"size_gb": swapSizeGB, "zram_enabled": boolOr(data.StorageSwapZRAM, false)},
		"data":        dataMap,
		"logs":        logsMap,
	}
	if standbyEnabled {
		partitionsMap["slot_b"] = map[string]interface{}{"size_gb": rootSizeGB, "filesystem": rootFstype}
	}

	encEnabled := boolOr(data.StorageEncryptionEnabled, false)
	encTPM2 := encEnabled && boolOr(data.StorageTPM2AutoUnlock, false)
	encPass := ""
	if encEnabled {
		encPass = strValue(data.StorageEncryptionPassphrase)
	}
	encryptionMap := map[string]interface{}{
		"enabled":          encEnabled,
		"tpm2_auto_unlock": encTPM2,
		"cipher":           "aes-xts-plain64",
		"key_size":         512,
	}
	if encPass != "" {
		encryptionMap["passphrase"] = encPass
	}

	systemRaidEnabled := boolOr(data.StorageSystemRAIDEnabled, false)
	storageMap := map[string]interface{}{
		"layout_mode":  layoutMode,
		"target_disks": targetDisks,
		"partitions":   partitionsMap,
		"encryption":   encryptionMap,
		"system_raid":  map[string]interface{}{"enabled": systemRaidEnabled, "level": "raid1"},
	}

	// Emit flat v0.16.2 axonwall-install --unattended keys alongside axonwall.storage.*.
	defaultInstallMode := "ab"
	if layoutMode == "single_root" || !standbyEnabled {
		defaultInstallMode = "rolling"
	}
	cloudConfig["install_mode"] = cmp.Or(trimValue(data.InstallMode), defaultInstallMode)
	cloudConfig["target_disk"] = targetDisks[0]
	if systemRaidEnabled || len(targetDisks) > 1 {
		cloudConfig["system_raid_disks"] = targetDisks
	}
	cloudConfig["slot_size_gb"] = rootSizeGB
	if boolOr(data.AllowWipeExisting, false) {
		cloudConfig["allow_wipe_existing"] = true
	}
	if encEnabled {
		cloudConfig["luks_enabled"] = true
		if encTPM2 {
			cloudConfig["luks_tpm2"] = true
		}
		if encPass != "" {
			cloudConfig["luks_passphrase"] = encPass
		}
	}

	zfsAlloc := trimValue(data.ZFSAllocMode)
	zfsSize := posInt64Or(data.ZFSSizeGB, 0)
	zfsTopo := trimValue(data.ZFSRaidTopology)
	if zfsAlloc != "" {
		cloudConfig["zfs_alloc_mode"] = zfsAlloc
	}
	if zfsSize > 0 {
		cloudConfig["zfs_size_gb"] = zfsSize
	}
	if zfsTopo != "" {
		cloudConfig["zfs_raid_topology"] = zfsTopo
	}
	for k, disks := range map[string][]string{
		"zfs_extra_disks": zfsExtra,
		"zfs_slog_disks":  zfsSlog,
		"zfs_l2arc_disks": zfsL2arc,
		"zfs_spare_disks": zfsSpare,
	} {
		if len(disks) > 0 {
			cloudConfig[k] = disks
		}
	}
	if len(zfsExtra) > 0 || zfsSize > 0 || (zfsAlloc != "" && zfsAlloc != "none") {
		zfsMap := map[string]interface{}{"enabled": true}
		if zfsTopo != "" {
			zfsMap["topology"] = zfsTopo
		}
		if len(zfsExtra) > 0 {
			zfsMap["extra_disks"] = zfsExtra
		}
		storageMap["zfs"] = zfsMap
	}
	return storageMap
}
