// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zextras/carbonio-configd/internal/logger"
)

// CO-5103: a run that rewrote nothing must not claim it generated the files.
func TestReportWrittenFiles(t *testing.T) {
	var buf bytes.Buffer

	logger.InitStructuredLogging(&logger.Config{Output: &buf, Level: logger.LogLevelInfo})

	reportWrittenFiles(context.Background(), nil)

	require.Contains(t, buf.String(), "No changes detected, proxy configuration files are already up to date")
	require.NotContains(t, buf.String(), "generated successfully")

	buf.Reset()

	reportWrittenFiles(context.Background(), []string{"/opt/zextras/conf/nginx/includes/nginx.conf.web"})

	require.Contains(t, buf.String(), "Rewrote proxy configuration file")
	require.Contains(t, buf.String(), "path=/opt/zextras/conf/nginx/includes/nginx.conf.web")
	require.Contains(t, buf.String(), "generated successfully")
	require.Contains(t, buf.String(), "rewritten=1")
	require.NotContains(t, buf.String(), "No changes detected")
}
