// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package mtaops

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/snapshot"
	"github.com/zextras/carbonio-configd/internal/sys"
)

// resolver implements the OperationResolver interface.
type resolver struct {
	baseDir string
	env     sys.System
}

// NewResolver creates a new operation resolver. MAPLOCAL lookups stat the
// mapped file through env.
func NewResolver(baseDir string, env sys.System) OperationResolver {
	return &resolver{
		baseDir: baseDir,
		env:     env,
	}
}

// ResolveValue resolves a value based on type (VAR, LOCAL, MAPLOCAL, or literal).
// FILE is deliberately absent: FILE values are config templates that must be run
// through the transformer, so they are resolved by configmgr.lookupFileKey.
func (r *resolver) ResolveValue(
	ctx context.Context, valueType, key string, snap *snapshot.Snapshot,
) (string, error) {
	ctx = logger.ContextWithComponentOnce(ctx, "mtaops")
	logger.DebugContext(ctx, "Resolving value",
		"type", valueType,
		"key", key)

	switch valueType {
	case configTypeVAR:
		return r.resolveVAR(ctx, key, snap)
	case configTypeLOCAL:
		return r.resolveLOCAL(ctx, key, snap)
	case "MAPLOCAL":
		return r.resolveMAPLOCAL(ctx, key)
	default:
		logger.DebugContext(ctx, "Literal value", "value", key)

		return key, nil
	}
}

// resolveVAR uses the legacy lookUpConfig precedence (server, then misc, then
// global) so per-server overrides (zmprov ms) win over the global value.
func (r *resolver) resolveVAR(ctx context.Context, key string, snap *snapshot.Snapshot) (string, error) {
	value, _ := snap.Var(key)
	if value == "" {
		logger.DebugContext(ctx, "VAR not found in server, misc or global config", "key", key)

		return "", nil
	}

	return strings.TrimSpace(value), nil
}

func (r *resolver) resolveLOCAL(ctx context.Context, key string, snap *snapshot.Snapshot) (string, error) {
	value, _ := snap.Local(key)
	if value == "" {
		logger.DebugContext(ctx, "LOCAL not found in local config", "key", key)

		return "", nil
	}

	return strings.TrimSpace(value), nil
}

func (r *resolver) resolveMAPLOCAL(ctx context.Context, key string) (string, error) {
	mappedFiles := mappedFilePaths(r.baseDir)

	filePath, exists := mappedFiles[key]
	if !exists {
		return "", fmt.Errorf("MAPLOCAL: unknown mapped file key: %s", key)
	}

	if _, err := r.env.FS.Stat(filePath); err != nil {
		if os.IsNotExist(err) {
			logger.DebugContext(ctx, "MAPLOCAL file does not exist",
				"key", key, "file_path", filePath)

			return "", nil
		}

		return "", fmt.Errorf("MAPLOCAL %s: error checking file %s: %w", key, filePath, err)
	}

	logger.DebugContext(ctx, "MAPLOCAL resolved (file exists)",
		"key", key, "file_path", filePath)

	return filePath, nil
}

// ResolvePostconfDirective resolves a POSTCONF directive value.
// Format: "POSTCONF key [TYPE value]"
// Examples:
//   - "POSTCONF mynetworks VAR zimbraMtaMyNetworks" -> resolve from VAR
//   - "POSTCONF smtp_banner literal text" -> use literal text
//
//nolint:lll // Function signature naturally exceeds line limit
func (r *resolver) ResolvePostconfDirective(
	ctx context.Context, key, valueType, valueKey string, snap *snapshot.Snapshot) (PostconfOperation, error) {
	ctx = logger.ContextWithComponentOnce(ctx, "mtaops")
	op := PostconfOperation{Key: key}

	// If no valueType/valueKey, this means clear the parameter (empty value)
	if valueType == "" && valueKey == "" {
		op.Value = ""
		return op, nil
	}

	// Resolve the value
	value, err := r.ResolveValue(ctx, valueType, valueKey, snap)
	if err != nil {
		return op, fmt.Errorf("failed to resolve POSTCONF %s: %w", key, err)
	}

	// Convert boolean values to yes/no for Postfix
	switch strings.ToUpper(value) {
	case "TRUE":
		value = "yes"
	case "FALSE":
		value = "no"
	}

	op.Value = value

	return op, nil
}

// ResolvePostconfdDirective resolves a POSTCONFD directive (delete parameter).
// Format: "POSTCONFD key"
func (r *resolver) ResolvePostconfdDirective(key string) PostconfdOperation {
	return PostconfdOperation{Key: key}
}

// ResolveLdapDirective resolves an LDAP directive value.
// Format: "LDAP key TYPE value"
// Example: "LDAP keyLDAPDBMaxsize LOCAL keyLDAPDBMaxsize"
func (r *resolver) ResolveLdapDirective(
	ctx context.Context, key, valueType, valueKey string, snap *snapshot.Snapshot,
) (LdapOperation, error) {
	ctx = logger.ContextWithComponentOnce(ctx, "mtaops")
	op := LdapOperation{Key: key}

	// Resolve the value
	value, err := r.ResolveValue(ctx, valueType, valueKey, snap)
	if err != nil {
		return op, fmt.Errorf("failed to resolve LDAP %s: %w", key, err)
	}

	op.Value = value

	return op, nil
}

// ResolveMapfileDirective resolves a MAPFILE directive.
// Format: "MAPFILE key" or "MAPLOCAL key"
func (r *resolver) ResolveMapfileDirective(
	key string, isLocal bool, snap *snapshot.Snapshot,
) (MapfileOperation, error) {
	op := MapfileOperation{
		Key:     key,
		IsLocal: isLocal,
	}

	// Get mapped file path
	mappedFiles := mappedFilePaths(r.baseDir)

	filePath, exists := mappedFiles[key]
	if !exists {
		return op, fmt.Errorf("unknown MAPFILE key: %s", key)
	}

	op.FilePath = filePath

	if !isLocal {
		// MAPFILE: Read base64-encoded data from LDAP
		base64Data, _ := snap.Var(key)
		op.Base64Data = base64Data
	}

	return op, nil
}
