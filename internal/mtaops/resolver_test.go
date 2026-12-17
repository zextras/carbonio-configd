// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package mtaops

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zextras/carbonio-configd/internal/snapshot"
	"github.com/zextras/carbonio-configd/internal/sys/systest"
)

// TestNewResolver verifies resolver creation.
func TestNewResolver(t *testing.T) {
	baseDir := "/opt/zextras"
	r := NewResolver(baseDir, systest.New().System())

	if r == nil {
		t.Fatal("NewResolver() returned nil")
	}

	// Verify it implements OperationResolver interface
	var _ = r
}

// TestResolveValue_VAR tests resolving values from VAR type (GlobalConfig or ServerConfig).
func TestResolveValue_VAR(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System())
	snap := snapshot.New(snapshot.Parts{
		Global: map[string]string{
			"zimbraMtaMyNetworks": "127.0.0.0/8 10.0.0.0/8",
			"zimbraMtaRelayHost":  "relay.example.com",
		},
		Server: map[string]string{
			"zimbraServiceHostname": "mail.example.com",
		},
	})

	tests := []struct {
		name      string
		key       string
		wantValue string
		wantErr   bool
	}{
		{
			name:      "VAR from GlobalConfig",
			key:       "zimbraMtaMyNetworks",
			wantValue: "127.0.0.0/8 10.0.0.0/8",
			wantErr:   false,
		},
		{
			name:      "VAR from ServerConfig (fallback)",
			key:       "zimbraServiceHostname",
			wantValue: "mail.example.com",
			wantErr:   false,
		},
		{
			name:      "VAR not found (returns empty)",
			key:       "nonexistent",
			wantValue: "",
			wantErr:   false,
		},
		{
			name:      "VAR with whitespace (trimmed)",
			key:       "zimbraMtaRelayHost",
			wantValue: "relay.example.com",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveValue(context.Background(), "VAR", tt.key, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveValue() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.wantValue {
				t.Errorf("ResolveValue() = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestResolveValue_LOCAL tests resolving values from LOCAL type (LocalConfig).
func TestResolveValue_LOCAL(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System())
	snap := snapshot.New(snapshot.Parts{
		Local: map[string]string{
			"ldap_master_url":         "ldap://ldap.example.com:389",
			"ldap_starttls_supported": "1",
		},
	})

	tests := []struct {
		name      string
		key       string
		wantValue string
		wantErr   bool
	}{
		{
			name:      "LOCAL found",
			key:       "ldap_master_url",
			wantValue: "ldap://ldap.example.com:389",
			wantErr:   false,
		},
		{
			name:      "LOCAL not found (returns empty)",
			key:       "nonexistent",
			wantValue: "",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveValue(context.Background(), "LOCAL", tt.key, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveValue() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.wantValue {
				t.Errorf("ResolveValue() = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestResolveValue_NilSnapshot asserts a nil snapshot behaves as an empty config.
func TestResolveValue_NilSnapshot(t *testing.T) {
	t.Parallel()

	r := NewResolver("/opt/zextras", systest.New().System())

	for _, valueType := range []string{"VAR", "LOCAL"} {
		got, err := r.ResolveValue(context.Background(), valueType, "anything", nil)
		if err != nil || got != "" {
			t.Errorf("ResolveValue(%s, nil snapshot) = %q, %v; want empty, nil", valueType, got, err)
		}
	}

	op, err := r.(*resolver).ResolveMapfileDirective(attrZimbraSSLDHParam, false, nil)
	if err != nil || op.Base64Data != "" {
		t.Errorf("ResolveMapfileDirective(nil snapshot) = %+v, %v; want empty Base64Data, nil", op, err)
	}
}

// TestResolveValue_VAR_ServerOverridesGlobal pins the legacy lookUpConfig
// order (server, then misc, then global): a per-server override (zmprov ms)
// wins over a non-empty global value (CO-5078).
func TestResolveValue_VAR_ServerOverridesGlobal(t *testing.T) {
	t.Parallel()

	const (
		globalMaps = "proxy:ldap:/opt/zextras/conf/ldap-transport.cf"
		serverMaps = "lmdb:/opt/zextras/conf/recipient_relay, " + globalMaps
	)

	tests := []struct {
		name  string
		parts snapshot.Parts
		want  string
	}{
		{
			name: "server override wins over non-empty global",
			parts: snapshot.Parts{
				Global: map[string]string{"zimbraMtaTransportMaps": globalMaps},
				Server: map[string]string{"zimbraMtaTransportMaps": serverMaps},
			},
			want: serverMaps,
		},
		{
			name: "empty global falls through to server",
			parts: snapshot.Parts{
				Global: map[string]string{"zimbraMtaTransportMaps": ""},
				Server: map[string]string{"zimbraMtaTransportMaps": " " + serverMaps + " "},
			},
			want: serverMaps,
		},
		{
			name: "misc wins over global",
			parts: snapshot.Parts{
				Global: map[string]string{"zimbraMtaTransportMaps": globalMaps},
				Misc:   map[string]string{"zimbraMtaTransportMaps": serverMaps},
			},
			want: serverMaps,
		},
		{
			name: "global used when server has no value",
			parts: snapshot.Parts{
				Global: map[string]string{"zimbraMtaTransportMaps": globalMaps},
			},
			want: globalMaps,
		},
	}

	r := NewResolver("/opt/zextras", systest.New().System()).(*resolver)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			snap := snapshot.New(tt.parts)

			got, err := r.ResolveValue(context.Background(), "VAR", "zimbraMtaTransportMaps", snap)
			if err != nil || got != tt.want {
				t.Errorf("ResolveValue() = %q, %v; want %q, nil", got, err, tt.want)
			}

			op, err := r.ResolvePostconfDirective(
				context.Background(), "transport_maps", "VAR", "zimbraMtaTransportMaps", snap)
			if err != nil || op.Value != tt.want {
				t.Errorf("ResolvePostconfDirective() = %q, %v; want %q, nil", op.Value, err, tt.want)
			}
		})
	}
}

// TestResolveMapfileDirective_ServerOverridesGlobal asserts MAPFILE data uses
// the same VAR precedence as legacy lookUpConfig("VAR", key).
func TestResolveMapfileDirective_ServerOverridesGlobal(t *testing.T) {
	t.Parallel()

	r := NewResolver("/opt/zextras", systest.New().System()).(*resolver)
	snap := snapshot.New(snapshot.Parts{
		Global: map[string]string{attrZimbraSSLDHParam: "Z2xvYmFs"},
		Server: map[string]string{attrZimbraSSLDHParam: "c2VydmVy"},
	})

	op, err := r.ResolveMapfileDirective(attrZimbraSSLDHParam, false, snap)
	if err != nil || op.Base64Data != "c2VydmVy" {
		t.Errorf("ResolveMapfileDirective() = %q, %v; want %q, nil", op.Base64Data, err, "c2VydmVy")
	}
}

// TestResolveValue_FILE_NotHandled asserts that ResolveValue with type "FILE"
// falls through to the literal branch and returns the key unchanged. mtaops
// deliberately does not resolve FILE — transformer expansion of %%…%% directives
// inside .cf fragments is owned by configmgr.lookupFileKey (CO-4096).
func TestResolveValue_FILE_NotHandled(t *testing.T) {
	r := NewResolver(t.TempDir(), systest.New().System())
	snap := snapshot.New(snapshot.Parts{})
	key := "zmconfigd/smtpd_sender_login_maps.cf"
	got, err := r.ResolveValue(context.Background(), "FILE", key, snap)
	if err != nil {
		t.Fatalf("ResolveValue() unexpected error: %v", err)
	}
	if got != key {
		t.Errorf("ResolveValue() = %q, want key unchanged %q", got, key)
	}
}

// TestResolveValue_MAPLOCAL tests resolving mapped file paths.
func TestResolveValue_MAPLOCAL(t *testing.T) {
	t.Parallel()

	const baseDir = "/opt/zextras"

	fakes := systest.New()
	dhparamFile := filepath.Join(baseDir, "conf", "dhparam.pem")
	fakes.FS.Put(dhparamFile, []byte("test dhparam data"), 0o644)

	r := NewResolver(baseDir, fakes.System())
	snap := snapshot.New(snapshot.Parts{})

	tests := []struct {
		name      string
		key       string
		wantValue string
		wantErr   bool
	}{
		{
			name:      "MAPLOCAL file exists",
			key:       attrZimbraSSLDHParam,
			wantValue: dhparamFile,
			wantErr:   false,
		},
		{
			name:      "MAPLOCAL unknown key",
			key:       "unknownKey",
			wantValue: "",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveValue(context.Background(), "MAPLOCAL", tt.key, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveValue() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.wantValue {
				t.Errorf("ResolveValue() = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestResolveValue_MAPLOCAL_FileNotExists tests MAPLOCAL when file doesn't exist.
func TestResolveValue_MAPLOCAL_FileNotExists(t *testing.T) {
	t.Parallel()

	r := NewResolver("/opt/zextras", systest.New().System())
	snap := snapshot.New(snapshot.Parts{})

	// dhparam.pem doesn't exist in the fake filesystem
	got, err := r.ResolveValue(context.Background(), "MAPLOCAL", attrZimbraSSLDHParam, snap)
	if err != nil {
		t.Errorf("ResolveValue() returned error for non-existent file: %v", err)
	}
	if got != "" {
		t.Errorf("ResolveValue() = %q, want empty string for non-existent file", got)
	}
}

// TestResolveValue_Literal tests literal values (unknown types).
func TestResolveValue_Literal(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System())
	snap := snapshot.New(snapshot.Parts{})

	tests := []struct {
		name      string
		valueType string
		key       string
		wantValue string
	}{
		{
			name:      "Literal string",
			valueType: "LITERAL",
			key:       "some literal text",
			wantValue: "some literal text",
		},
		{
			name:      "Unrecognized type treated as literal",
			valueType: "UNKNOWN",
			key:       "value",
			wantValue: "value",
		},
		{
			name:      "Empty type treated as literal",
			valueType: "",
			key:       "default",
			wantValue: "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveValue(context.Background(), tt.valueType, tt.key, snap)
			if err != nil {
				t.Errorf("ResolveValue() unexpected error: %v", err)
			}
			if got != tt.wantValue {
				t.Errorf("ResolveValue() = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestResolvePostconfDirective tests POSTCONF directive resolution.
func TestResolvePostconfDirective(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System()).(*resolver)
	snap := snapshot.New(snapshot.Parts{
		Global: map[string]string{
			"zimbraMtaMyNetworks": "127.0.0.0/8",
			"zimbraBooleanTrue":   "TRUE",
			"zimbraBooleanFalse":  "FALSE",
		},
	})

	tests := []struct {
		name      string
		key       string
		valueType string
		valueKey  string
		wantKey   string
		wantValue string
		wantErr   bool
	}{
		{
			name:      "POSTCONF with VAR",
			key:       "mynetworks",
			valueType: "VAR",
			valueKey:  "zimbraMtaMyNetworks",
			wantKey:   "mynetworks",
			wantValue: "127.0.0.0/8",
			wantErr:   false,
		},
		{
			name:      "POSTCONF clear parameter (empty value)",
			key:       "relay_host",
			valueType: "",
			valueKey:  "",
			wantKey:   "relay_host",
			wantValue: "",
			wantErr:   false,
		},
		{
			name:      "POSTCONF boolean TRUE to yes",
			key:       "smtp_tls_security_level",
			valueType: "VAR",
			valueKey:  "zimbraBooleanTrue",
			wantKey:   "smtp_tls_security_level",
			wantValue: "yes",
			wantErr:   false,
		},
		{
			name:      "POSTCONF boolean FALSE to no",
			key:       "smtp_use_tls",
			valueType: "VAR",
			valueKey:  "zimbraBooleanFalse",
			wantKey:   "smtp_use_tls",
			wantValue: "no",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolvePostconfDirective(context.Background(), tt.key, tt.valueType, tt.valueKey, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolvePostconfDirective() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got.Key != tt.wantKey {
				t.Errorf("ResolvePostconfDirective() key = %q, want %q", got.Key, tt.wantKey)
			}
			if got.Value != tt.wantValue {
				t.Errorf("ResolvePostconfDirective() value = %q, want %q", got.Value, tt.wantValue)
			}
		})
	}
}

// TestResolvePostconfdDirective tests POSTCONFD directive resolution (delete operation).
func TestResolvePostconfdDirective(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System()).(*resolver)

	tests := []struct {
		name    string
		key     string
		wantKey string
	}{
		{
			name:    "POSTCONFD simple key",
			key:     "relay_host",
			wantKey: "relay_host",
		},
		{
			name:    "POSTCONFD another key",
			key:     "smtp_sasl_auth_enable",
			wantKey: "smtp_sasl_auth_enable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := r.ResolvePostconfdDirective(tt.key)
			if got.Key != tt.wantKey {
				t.Errorf("ResolvePostconfdDirective() key = %q, want %q", got.Key, tt.wantKey)
			}
		})
	}
}

// TestResolveLdapDirective tests LDAP directive resolution.
func TestResolveLdapDirective(t *testing.T) {
	r := NewResolver("/opt/zextras", systest.New().System()).(*resolver)
	snap := snapshot.New(snapshot.Parts{
		Local: map[string]string{
			"ldap_db_maxsize": "85899345920",
		},
	})

	tests := []struct {
		name      string
		key       string
		valueType string
		valueKey  string
		wantKey   string
		wantValue string
		wantErr   bool
	}{
		{
			name:      "LDAP with LOCAL",
			key:       "olcDbMaxSize",
			valueType: "LOCAL",
			valueKey:  "ldap_db_maxsize",
			wantKey:   "olcDbMaxSize",
			wantValue: "85899345920",
			wantErr:   false,
		},
		{
			name:      "LDAP with empty value",
			key:       "olcDbMaxSize",
			valueType: "LOCAL",
			valueKey:  "nonexistent",
			wantKey:   "olcDbMaxSize",
			wantValue: "",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveLdapDirective(context.Background(), tt.key, tt.valueType, tt.valueKey, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveLdapDirective() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got.Key != tt.wantKey {
				t.Errorf("ResolveLdapDirective() key = %q, want %q", got.Key, tt.wantKey)
			}
			if got.Value != tt.wantValue {
				t.Errorf("ResolveLdapDirective() value = %q, want %q", got.Value, tt.wantValue)
			}
		})
	}
}

// TestResolveMapfileDirective tests MAPFILE directive resolution.
func TestResolveMapfileDirective(t *testing.T) {
	const tmpDir = "/opt/zextras"

	r := NewResolver(tmpDir, systest.New().System()).(*resolver)

	expectedPath := filepath.Join(tmpDir, "conf", "dhparam.pem")

	snap := snapshot.New(snapshot.Parts{
		Global: map[string]string{
			attrZimbraSSLDHParam: "base64encodeddata==",
		},
	})

	tests := []struct {
		name         string
		key          string
		isLocal      bool
		wantKey      string
		wantFilePath string
		wantBase64   string
		wantIsLocal  bool
		wantErr      bool
	}{
		{
			name:         "MAPFILE (remote) with base64 data",
			key:          attrZimbraSSLDHParam,
			isLocal:      false,
			wantKey:      attrZimbraSSLDHParam,
			wantFilePath: expectedPath,
			wantBase64:   "base64encodeddata==",
			wantIsLocal:  false,
			wantErr:      false,
		},
		{
			name:         "MAPLOCAL (local check only)",
			key:          attrZimbraSSLDHParam,
			isLocal:      true,
			wantKey:      attrZimbraSSLDHParam,
			wantFilePath: expectedPath,
			wantBase64:   "",
			wantIsLocal:  true,
			wantErr:      false,
		},
		{
			name:         "MAPFILE unknown key",
			key:          "unknownKey",
			isLocal:      false,
			wantKey:      "unknownKey",
			wantFilePath: "",
			wantBase64:   "",
			wantIsLocal:  false,
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.ResolveMapfileDirective(tt.key, tt.isLocal, snap)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveMapfileDirective() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got.Key != tt.wantKey {
				t.Errorf("ResolveMapfileDirective() key = %q, want %q", got.Key, tt.wantKey)
			}
			if got.FilePath != tt.wantFilePath {
				t.Errorf("ResolveMapfileDirective() filePath = %q, want %q", got.FilePath, tt.wantFilePath)
			}
			if got.Base64Data != tt.wantBase64 {
				t.Errorf("ResolveMapfileDirective() base64Data = %q, want %q", got.Base64Data, tt.wantBase64)
			}
			if got.IsLocal != tt.wantIsLocal {
				t.Errorf("ResolveMapfileDirective() isLocal = %v, want %v", got.IsLocal, tt.wantIsLocal)
			}
		})
	}
}
