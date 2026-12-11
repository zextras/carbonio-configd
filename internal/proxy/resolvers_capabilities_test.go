// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

// Package proxy - capabilities resolver tests
package proxy

import (
	"context"
	"slices"
	"testing"

	"github.com/zextras/carbonio-configd/internal/config"
	"github.com/zextras/carbonio-configd/internal/config/configtest"
	"github.com/zextras/carbonio-configd/internal/sys"
)

// TestResolvePOP3Capabilities tests all branches of resolvePOP3Capabilities
func TestResolvePOP3Capabilities(t *testing.T) {
	tests := []struct {
		name       string
		globalData *config.ConfigMap
		expected   []string
	}{
		{
			name:       "no attribute returns defaults",
			globalData: configtest.NewConfigMapFrom(map[string]string{}),
			expected:   defaultPOP3Capabilities,
		},
		{
			name:       "custom single capability",
			globalData: configtest.NewConfigMapFrom(map[string]string{"zimbraReverseProxyPop3EnabledCapability": "TOP"}),
			expected:   []string{"TOP"},
		},
		{
			name: "custom multi-line capabilities",
			globalData: configtest.NewConfigMapFrom(map[string]string{
				"zimbraReverseProxyPop3EnabledCapability": "TOP\nUIDL\nUSER",
			}),
			expected: []string{"TOP", "UIDL", "USER"},
		},
		{
			name: "capability with spaces (like pop3ExpireCapability)",
			globalData: configtest.NewConfigMapFrom(map[string]string{
				"zimbraReverseProxyPop3EnabledCapability": "EXPIRE 31 USER\nTOP",
			}),
			expected: []string{"EXPIRE 31 USER", "TOP"},
		},
		{
			name: "empty lines are filtered",
			globalData: configtest.NewConfigMapFrom(map[string]string{
				"zimbraReverseProxyPop3EnabledCapability": "TOP\n\nUIDL\n",
			}),
			expected: []string{"TOP", "UIDL"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &Generator{
				env:          sys.Real(),
				GlobalConfig: &config.GlobalConfig{Data: tt.globalData},
			}
			result, err := g.resolvePOP3Capabilities(context.Background())
			if err != nil {
				t.Fatalf("resolvePOP3Capabilities failed: %v", err)
			}
			caps, ok := result.([]string)
			if !ok {
				t.Fatalf("expected []string, got %T", result)
			}
			if len(caps) != len(tt.expected) {
				t.Fatalf("expected %v caps, got %v: %v", len(tt.expected), len(caps), caps)
			}
			for i, c := range caps {
				if c != tt.expected[i] {
					t.Errorf("caps[%d]: expected %q, got %q", i, tt.expected[i], c)
				}
			}
		})
	}
}

// TestResolveIMAPCapabilities tests all branches of resolveIMAPCapabilities
func TestResolveIMAPCapabilities(t *testing.T) {
	defaultCaps := []string{
		"IMAP4rev1", "ID", "LITERAL+", "SASL-IR", "IDLE", "NAMESPACE",
		"ACL", "BINARY", "CATENATE", "CHILDREN", "CONDSTORE", "ENABLE",
		"ESEARCH", "ESORT", "I18NLEVEL=1", "LIST-EXTENDED", "LIST-STATUS",
		"MULTIAPPEND", "QRESYNC", "RIGHTS=ektx", "SEARCHRES",
		"SORT", "THREAD=ORDEREDSUBJECT", "UIDPLUS", "UNSELECT", "WITHIN", "XLIST",
	}

	tests := []struct {
		name           string
		globalData     *config.ConfigMap
		expectDefaults bool
		expectContains string
	}{
		{
			name:           "no attribute returns defaults",
			globalData:     configtest.NewConfigMapFrom(map[string]string{}),
			expectDefaults: true,
		},
		{
			name: "custom capabilities from config",
			globalData: configtest.NewConfigMapFrom(map[string]string{
				"zimbraReverseProxyImapEnabledCapability": "IMAP4rev1 IDLE",
			}),
			expectContains: "IMAP4rev1",
		},
		{
			name: "comma-separated capabilities",
			globalData: configtest.NewConfigMapFrom(map[string]string{
				"zimbraReverseProxyImapEnabledCapability": "IMAP4rev1,IDLE,NAMESPACE",
			}),
			expectContains: "IMAP4rev1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &Generator{
				env:          sys.Real(),
				GlobalConfig: &config.GlobalConfig{Data: tt.globalData},
			}
			result, err := g.resolveIMAPCapabilities(context.Background())
			if err != nil {
				t.Fatalf("resolveIMAPCapabilities failed: %v", err)
			}
			caps, ok := result.([]string)
			if !ok {
				t.Fatalf("expected []string, got %T", result)
			}
			if tt.expectDefaults {
				if !slices.Equal(caps, defaultCaps) {
					t.Fatalf("expected default caps %v, got %v", defaultCaps, caps)
				}
				// The mailbox no longer implements RFC 2087 (CO-4098).
				if slices.Contains(caps, "QUOTA") {
					t.Errorf("default caps must not advertise QUOTA, got %v", caps)
				}
				return
			}
			if tt.expectContains != "" {
				found := slices.Contains(caps, tt.expectContains)
				if !found {
					t.Errorf("expected capabilities to contain %q, got %v", tt.expectContains, caps)
				}
			}
		})
	}
}

// TestFormatCapabilities tests formatCapabilities
func TestFormatCapabilities(t *testing.T) {
	t.Run("formats string slice into quoted space-separated string", func(t *testing.T) {
		result, err := formatCapabilities([]string{"IMAP4rev1", "ID", "LITERAL+"}, "IMAP")
		if err != nil {
			t.Fatalf("formatCapabilities failed: %v", err)
		}
		expected := ` "IMAP4rev1" "ID" "LITERAL+"`
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})

	t.Run("returns error for non-string-slice input", func(t *testing.T) {
		_, err := formatCapabilities(42, "IMAP")
		if err == nil {
			t.Error("expected error for non-[]string input")
		}
	})
}

// TestFormatIMAPCapabilities tests formatIMAPCapabilities
func TestFormatIMAPCapabilities(t *testing.T) {
	t.Run("formats IMAP capabilities correctly", func(t *testing.T) {
		result, err := formatIMAPCapabilities([]string{"IMAP4rev1", "IDLE"})
		if err != nil {
			t.Fatalf("formatIMAPCapabilities failed: %v", err)
		}
		expected := ` "IMAP4rev1" "IDLE"`
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})

	t.Run("returns error for non-string-slice input", func(t *testing.T) {
		_, err := formatIMAPCapabilities("not-a-slice")
		if err == nil {
			t.Error("expected error for non-[]string input")
		}
	})
}

// TestFormatPOP3Capabilities tests formatPOP3Capabilities
func TestFormatPOP3Capabilities(t *testing.T) {
	t.Run("formats POP3 capabilities correctly", func(t *testing.T) {
		result, err := formatPOP3Capabilities([]string{"TOP", "UIDL", "USER"})
		if err != nil {
			t.Fatalf("formatPOP3Capabilities failed: %v", err)
		}
		expected := ` "TOP" "UIDL" "USER"`
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})

	t.Run("returns error for non-string-slice input", func(t *testing.T) {
		_, err := formatPOP3Capabilities(42)
		if err == nil {
			t.Error("expected error for non-[]string input")
		}
	})
}

// TestResolvePOP3Capabilities_WhitespaceOnly tests resolvePOP3Capabilities with whitespace-only input
func TestResolvePOP3Capabilities_WhitespaceOnly(t *testing.T) {
	g := &Generator{
		env: sys.Real(),
		GlobalConfig: &config.GlobalConfig{Data: configtest.NewConfigMapFrom(map[string]string{
			"zimbraReverseProxyPop3EnabledCapability": "\n\n\n",
		})},
	}

	result, err := g.resolvePOP3Capabilities(context.Background())
	if err != nil {
		t.Fatalf("resolvePOP3Capabilities failed: %v", err)
	}

	caps, ok := result.([]string)
	if !ok {
		t.Fatalf("expected []string, got %T", result)
	}

	if len(caps) != len(defaultPOP3Capabilities) {
		t.Errorf("expected %d default capabilities for whitespace-only input, got %d: %v",
			len(defaultPOP3Capabilities), len(caps), caps)
	}
}
