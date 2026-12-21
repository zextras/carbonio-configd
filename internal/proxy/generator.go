// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

// Package proxy - main proxy configuration generation
package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/proxy/tmpl"
	"github.com/zextras/carbonio-configd/internal/sys"
	"github.com/zextras/carbonio-configd/internal/tracing"
)

const (
	// generatedFileMode is the mode of every generated proxy config file
	// (legacy ProxyConfGen output is 0640 zextras:zextras).
	generatedFileMode os.FileMode = 0o640
	// confGenSuccessMarker / confGenErrorMarker are the result markers legacy
	// ProxyConfGen appends to nginx.conf for zmnginxctl.
	confGenSuccessMarker = "__SUCCESS__"
	confGenErrorMarker   = "__CONF_GEN_ERROR__:"
)

// DiscoverTemplates scans the template directory and returns a list of template files
// Templates are discovered from:
// 1. conf/nginx/templates/ (standard templates)
// 2. conf/nginx/templates_custom/ (custom overrides, if present)
//
// Custom templates take precedence over standard templates with the same name
func (g *Generator) DiscoverTemplates(ctx context.Context) ([]string, error) {
	ctx = logger.ContextWithComponentOnce(ctx, "proxy")
	logger.DebugContext(ctx, "Discovering templates",
		"template_dir", g.TemplateDir)

	standardTemplates, err := discoverTemplatesInDir(g.env.FS, g.TemplateDir)
	if err != nil {
		return nil, fmt.Errorf("failed to discover standard templates: %w", err)
	}

	logger.DebugContext(ctx, "Found standard templates",
		"count", len(standardTemplates))

	// Check for custom template directory
	customTemplateDir := filepath.Join(g.ConfDir, "nginx", "templates_custom")
	customTemplates := make(map[string]string)

	if _, err := g.env.FS.Stat(customTemplateDir); err == nil {
		// Custom directory exists, scan it
		customFiles, err := discoverTemplatesInDir(g.env.FS, customTemplateDir)
		if err != nil {
			logger.ErrorContext(ctx, "Failed to scan custom templates",
				"error", err)
		} else {
			logger.DebugContext(ctx, "Found custom templates",
				"count", len(customFiles))

			for _, path := range customFiles {
				basename := filepath.Base(path)
				customTemplates[basename] = path
			}
		}
	}

	// Build final template list: custom templates override standard ones
	templateMap := make(map[string]string)

	for _, path := range standardTemplates {
		basename := filepath.Base(path)
		templateMap[basename] = path
	}

	// Override with custom templates
	for basename, customPath := range customTemplates {
		logger.InfoContext(ctx, "Using custom template",
			"basename", basename)
		templateMap[basename] = customPath
	}

	// Convert map to sorted list for deterministic ordering
	templates := make([]string, 0, len(templateMap))
	for _, path := range templateMap {
		templates = append(templates, path)
	}

	sort.Strings(templates)

	logger.DebugContext(ctx, "Discovered templates",
		"total_count", len(templates))

	return templates, nil
}

// discoverTemplatesInDir scans a directory for .template files
func discoverTemplatesInDir(fsys sys.FS, dir string) ([]string, error) {
	var templates []string

	// Check if directory exists
	if _, err := fsys.Stat(dir); os.IsNotExist(err) {
		return templates, nil
	}

	// Walk directory and find .template files
	err := fsys.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Skip directories
		if d.IsDir() {
			return nil
		}

		// Only include .template files
		if strings.HasSuffix(path, ".template") {
			templates = append(templates, path)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return templates, nil
}

// GenerateAll generates all nginx configuration files from templates
// This is the main entry point for proxy configuration generation
func (g *Generator) GenerateAll(ctx context.Context) error {
	ctx = logger.ContextWithComponentOnce(ctx, "proxy")

	ctx, span := tracing.StartSpanContext(ctx, "GenerateAllProxyConfigs")
	defer tracing.EndSpan(span)

	startTime := time.Now()
	g.confBody = nil
	g.written = nil

	logger.DebugContext(ctx, "Starting nginx proxy configuration generation")

	// Discover all templates
	discoverStart := time.Now()
	templates, err := g.DiscoverTemplates(ctx)
	discoverDuration := time.Since(discoverStart)
	logger.DebugContext(ctx, "Timing: Template discovery took",
		"duration_seconds", discoverDuration.Seconds())

	if err != nil {
		return g.failGeneration(ctx, fmt.Errorf("failed to discover templates: %w", err))
	}

	if len(templates) == 0 {
		return g.failGeneration(ctx, fmt.Errorf("no templates found in %s", g.TemplateDir))
	}

	// Ensure includes directory exists
	if !g.DryRun {
		if err := g.ensureIncludesDir(ctx); err != nil {
			return g.failGeneration(ctx, fmt.Errorf("failed to create includes directory: %w", err))
		}
	}

	// Create a single template processor for all templates (reuse across templates)
	// This avoids creating 40+ processor instances with duplicate regex compilations
	// Note: Upstream data is prefetched in NewGenerator() before variable resolution
	processorStart := time.Now()
	processor := NewTemplateProcessor(g, g.env.FS, g.TemplateDir, g.IncludesDir)
	processorDuration := time.Since(processorStart)
	logger.DebugContext(ctx, "Timing: Processor creation took",
		"duration_seconds", processorDuration.Seconds())

	logger.DebugContext(ctx, "Created reusable template processor",
		"template_count", len(templates))

	// Deploy per-domain certificate/key files before rendering templates that
	// reference them (legacy ProxyConfGen.java:2224-2240).
	if err := processor.syncDomainCerts(ctx); err != nil {
		return g.failGeneration(ctx, fmt.Errorf("failed to sync domain certificates: %w", err))
	}

	if g.ForceDNSResolution {
		if err := g.checkVirtualHostnames(ctx, processor); err != nil {
			return g.failGeneration(ctx, err)
		}
	}

	// Process each template
	res := g.processTemplates(ctx, processor, templates)
	successCount, errorCount, firstErr := res.success, res.failed, res.firstErr
	totalProcessingTime := res.elapsed

	totalDuration := time.Since(startTime)
	logger.DebugContext(ctx, "Timing: Template generation totals",
		"discovery_seconds", discoverDuration.Seconds(),
		"processor_seconds", processorDuration.Seconds(),
		"processing_seconds", totalProcessingTime.Seconds(),
		"total_seconds", totalDuration.Seconds())

	// Summary
	logger.DebugContext(ctx, "Nginx proxy configuration generation complete",
		"succeeded", successCount,
		"failed", errorCount)

	if errorCount > 0 {
		g.appendConfGenResult(ctx, confGenErrorMarker+firstErr.Error())

		return fmt.Errorf("failed to process %d templates", errorCount)
	}

	g.appendConfGenResult(ctx, confGenSuccessMarker)

	return nil
}

// templateRunResult summarizes a pass over all templates.
type templateRunResult struct {
	success  int
	failed   int
	firstErr error
	elapsed  time.Duration // time spent in successful template renders
}

// processTemplates renders every template, continuing past failures and
// recording the first error.
func (g *Generator) processTemplates(
	ctx context.Context, processor *TemplateProcessor, templates []string,
) templateRunResult {
	var res templateRunResult

	for _, templatePath := range templates {
		templateName := filepath.Base(templatePath)
		logger.DebugContext(ctx, "Processing template",
			"name", templateName)

		outputName, ok := g.outputName(templateName)
		if !ok {
			continue
		}

		templateStart := time.Now()

		if err := g.ProcessTemplateWithProcessor(ctx, processor, templatePath, outputName); err != nil {
			logger.ErrorContext(ctx, "Failed to process template",
				"name", templateName,
				"error", err)

			res.failed++

			if res.firstErr == nil {
				res.firstErr = err
			}

			continue
		}

		templateDuration := time.Since(templateStart)
		res.elapsed += templateDuration
		logger.DebugContext(ctx, "Timing: Template processing time",
			"name", templateName,
			"duration_seconds", templateDuration.Seconds())

		res.success++

		if g.Verbose {
			logger.DebugContext(ctx, "Successfully generated file",
				"name", outputName)
		}
	}

	return res
}

// failGeneration records err as the result of this run in nginx.conf and
// returns it, so an aborted run is never reported as the earlier run's success.
func (g *Generator) failGeneration(ctx context.Context, err error) error {
	g.appendConfGenResult(ctx, confGenErrorMarker+err.Error())

	return err
}

// appendConfGenResult appends "\n#<text>\n" to ConfDir/nginx.conf so that
// zmnginxctl restart can detect generation problems. Legacy
// ProxyConfGen.appendConfGenResultToConf: skipped on dry-run and when the file
// does not exist; write failures are ignored.
//
// A run that left nginx.conf unchanged (writeFile skipped it, so it still ends
// with the marker of an earlier run) appends nothing when that marker already
// is text, and otherwise replaces the stale marker, so the file always ends
// with the marker of the latest run.
func (g *Generator) appendConfGenResult(ctx context.Context, text string) {
	if g.DryRun {
		return
	}

	// The text may carry newlines (wrapped errors); in nginx.conf they would
	// end the comment and inject directives.
	marker := "\n#" + resultMarkerNewlines.Replace(text) + "\n"
	path := g.confPath()

	if g.refreshResultMarker(ctx, path, marker) || g.replaceStaleMarker(ctx, path, marker) {
		return
	}

	//nolint:gosec // G304: path is ConfDir joined with a constant file name
	f, err := g.env.FS.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return
	}

	if _, err := f.WriteString(marker); err != nil {
		logger.WarnContext(ctx, "Failed to append generation result to nginx.conf", "error", err)
	}

	if err := f.Close(); err != nil {
		logger.WarnContext(ctx, "Failed to close nginx.conf", "error", err)
	}
}

var resultMarkerNewlines = strings.NewReplacer("\r", " ", "\n", " ")

// replaceStaleMarker handles a run that aborted before rendering nginx.conf:
// the file still ends with an earlier run's marker, which is replaced instead
// of piling markers up run after run. It reports false when the file is
// missing, unreadable, or has no earlier marker.
func (g *Generator) replaceStaleMarker(ctx context.Context, path, marker string) bool {
	if g.confBody != nil {
		return false
	}

	//nolint:gosec // G304: path is ConfDir joined with a constant file name
	existing, err := g.env.FS.ReadFile(path)
	if err != nil {
		return false
	}

	body := trimResultMarkers(existing)
	if len(body) == len(existing) {
		return false
	}

	updated := append(bytes.Clone(body), marker...)
	if bytes.Equal(updated, existing) {
		return true
	}

	if err := g.env.FS.WriteFileAtomic(path, updated, generatedFileMode); err != nil {
		logger.WarnContext(ctx, "Failed to update generation result in nginx.conf", "error", err)
	}

	return true
}

// trimResultMarkers removes the trailing result marker blocks
// ("\n#__SUCCESS__\n", "\n#__CONF_GEN_ERROR__:...\n") appendConfGenResult wrote.
func trimResultMarkers(b []byte) []byte {
	for {
		trimmed, ok := bytes.CutSuffix(b, []byte("\n"))
		if !ok {
			return b
		}

		i := bytes.LastIndexByte(trimmed, '\n')
		if i < 0 {
			return b
		}

		line := trimmed[i+1:]
		if !bytes.HasPrefix(line, []byte("#"+confGenSuccessMarker)) &&
			!bytes.HasPrefix(line, []byte("#"+confGenErrorMarker)) {
			return b
		}

		b = b[:i]
	}
}

// refreshResultMarker handles the file that writeFile left untouched because
// it already held this run's rendered content plus an earlier run's marker:
// it leaves a file that already ends with marker as it is and replaces any
// other marker. It reports false when the file is not in that state (freshly
// written without marker, or unreadable), so the caller appends the marker.
func (g *Generator) refreshResultMarker(ctx context.Context, path, marker string) bool {
	if g.confBody == nil {
		return false
	}

	//nolint:gosec // G304: path is ConfDir joined with a constant file name
	existing, err := g.env.FS.ReadFile(path)
	if err != nil || !hasResultMarker(existing, g.confBody) {
		return false
	}

	if string(existing[len(g.confBody):]) == marker {
		return true
	}

	updated := append(bytes.Clone(g.confBody), marker...)
	if err := g.env.FS.WriteFileAtomic(path, updated, generatedFileMode); err != nil {
		logger.WarnContext(ctx, "Failed to update generation result in nginx.conf", "error", err)
	}

	return true
}

// prefetchOperation executes a single prefetch operation with timing and error logging.
func (g *Generator) prefetchOperation(
	ctx context.Context,
	name string,
	fn func() (any, error),
	errChan chan<- error) {
	t := time.Now()

	logger.DebugContext(ctx, "Prefetching "+name)

	if _, err := fn(); err != nil {
		logger.WarnContext(ctx, "Failed to prefetch "+name,
			"error", err,
			"duration_seconds", time.Since(t).Seconds())

		errChan <- err
	} else {
		logger.DebugContext(ctx, "Prefetched "+name+" successfully",
			"duration_seconds", time.Since(t).Seconds())
	}
}

// PrefetchUpstreamData fetches all upstream LDAP data in parallel to populate the cache.
// This is called before template processing to avoid sequential cache misses during template rendering.
// Expected time savings: 3-4 seconds (parallel execution vs sequential cache misses)
func (g *Generator) PrefetchUpstreamData(ctx context.Context) error {
	ctx = logger.ContextWithComponentOnce(ctx, "proxy")
	logger.DebugContext(ctx, "Prefetching upstream LDAP data in parallel")

	t1 := time.Now()

	var wg sync.WaitGroup

	errChan := make(chan error, 3) // 3 query types

	// Prefetch getAllReverseProxyBackends
	wg.Go(func() {
		g.prefetchOperation(ctx, "getAllReverseProxyBackends", func() (any, error) {
			return g.getAllReverseProxyBackends(ctx)
		}, errChan)
	})

	// Prefetch getAllReverseProxyBackendsSSL
	wg.Go(func() {
		g.prefetchOperation(ctx, "getAllReverseProxyBackendsSSL", func() (any, error) {
			return g.getAllReverseProxyBackendsSSL(ctx)
		}, errChan)
	})

	// Wait for all prefetch operations to complete
	wg.Wait()
	close(errChan)

	dt := time.Since(t1)
	logger.DebugContext(ctx, "Prefetch completed",
		"duration_seconds", dt.Seconds())

	// Collect errors (but don't fail - queries will happen on-demand)
	var errors []error
	for err := range errChan {
		errors = append(errors, err)
	}

	if len(errors) > 0 {
		return fmt.Errorf("prefetch completed with %d errors (first: %w)", len(errors), errors[0])
	}

	return nil
}

// ProcessTemplateWithProcessor processes a single template using an existing processor
// This allows processor reuse across multiple templates for better performance
func (g *Generator) ProcessTemplateWithProcessor(
	ctx context.Context, processor *TemplateProcessor, templatePath, outputName string,
) error {
	ctx = logger.ContextWithComponentOnce(ctx, "proxy")
	logger.DebugContext(ctx, "Processing template with reused processor",
		"template", templatePath,
		"output", outputName)

	// Load template
	tpl, err := processor.LoadTemplate(ctx, templatePath)
	if err != nil {
		return fmt.Errorf("failed to load template %s: %w", templatePath, err)
	}

	logger.DebugContext(ctx, "Template loaded",
		"template", templatePath,
		"line_count", len(tpl.Lines))

	// Process template
	result, err := processor.ProcessTemplate(ctx, tpl)
	if err != nil {
		return fmt.Errorf("failed to process template %s: %w", templatePath, err)
	}

	logger.DebugContext(ctx, "Template processed",
		"template", templatePath,
		"byte_count", len(result))

	// Write output file. The main entry-point config (nginx.conf, rendered from
	// nginx.conf.template) must live in ConfDir — that's where nginx -c points.
	// All other rendered templates go into the IncludesDir.
	outputPath := g.outputPath(outputName)

	logger.DebugContext(ctx, "Writing output file",
		"path", outputPath,
		"byte_count", len(result))

	if outputName == g.confPrefix() {
		g.confBody = []byte(result)
	}

	if err := g.writeFile(ctx, outputPath, []byte(result)); err != nil {
		return fmt.Errorf("failed to write output %s: %w", outputPath, err)
	}

	logger.DebugContext(ctx, "Successfully wrote file",
		"path", outputPath)

	return nil
}

// outputPath is where the generated file outputName goes: the main entry-point
// config (nginx.conf) lives in ConfDir, every other file in IncludesDir.
func (g *Generator) outputPath(outputName string) string {
	if outputName == g.confPrefix() {
		return filepath.Join(g.ConfDir, outputName)
	}

	return filepath.Join(g.IncludesDir, outputName)
}

// ensureIncludesDir creates the includes directory if it doesn't exist
func (g *Generator) ensureIncludesDir(ctx context.Context) error {
	if err := g.env.FS.MkdirAll(g.IncludesDir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	logger.DebugContext(ctx, "Includes directory ready",
		"path", g.IncludesDir)

	return nil
}

// writeFile writes a file atomically with proper permissions via
// FS.WriteFileAtomic (write temp file → fsync → chmod → rename), ensuring
// no partial updates are ever visible. A target that is already a regular
// file (not a symlink) with identical bytes and mode is left untouched: the
// fsync + rename costs tens of milliseconds per file on slow disks.
func (g *Generator) writeFile(ctx context.Context, path string, content []byte) error {
	if g.DryRun {
		logger.DebugContext(ctx, "DRY-RUN: Would write file",
			"byte_count", len(content),
			"path", path)

		return nil
	}

	if g.isUnchanged(path, content) {
		logger.DebugContext(ctx, "Unchanged, skipping write",
			"byte_count", len(content),
			"path", path)

		return nil
	}

	// Mode 0640: owner/group only, matching the files legacy ProxyConfGen produces
	// (zextras:zextras); the nginx worker runs as the zextras user.
	if err := g.env.FS.WriteFileAtomic(path, content, generatedFileMode); err != nil {
		return fmt.Errorf("failed to write file %s: %w", path, err)
	}

	g.written = append(g.written, path)

	logger.DebugContext(ctx, "Wrote file",
		"byte_count", len(content),
		"path", path)

	return nil
}

// WrittenFiles returns the generated files the last GenerateAll run wrote, in
// generation order. A file whose content and mode already matched is skipped by
// writeFile and is not listed, so an empty result means nothing changed.
func (g *Generator) WrittenFiles() []string {
	return g.written
}

// isUnchanged reports whether path is a regular file (a symlink is never
// treated as unchanged, so it gets replaced) whose permission bits are
// generatedFileMode and whose bytes equal content. The main nginx.conf also
// counts when it is content followed by the result marker of an earlier run
// (appendConfGenResult), which is not part of the rendered content.
func (g *Generator) isUnchanged(path string, content []byte) bool {
	info, err := g.env.FS.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != generatedFileMode {
		return false
	}

	//nolint:gosec // G304: path is a generated proxy config file under ConfDir/IncludesDir
	existing, err := g.env.FS.ReadFile(path)
	if err != nil {
		return false
	}

	return bytes.Equal(existing, content) ||
		(path == g.confPath() && hasResultMarker(existing, content))
}

// hasResultMarker reports whether existing is body followed by one result
// marker block, "\n#<text>\n" as appendConfGenResult writes it.
func hasResultMarker(existing, body []byte) bool {
	tail, found := bytes.CutPrefix(existing, body)

	return found && len(tail) >= 3 && tail[0] == '\n' && tail[1] == '#' && tail[len(tail)-1] == '\n'
}

// confPath is the main entry-point config, the one nginx -c points at.
func (g *Generator) confPath() string {
	return filepath.Join(g.ConfDir, g.confPrefix())
}

// outputName maps a template file name to the file it generates: the
// template prefix is replaced by the config prefix and the .template suffix
// dropped. With a non-default template prefix only the templates of that
// prefix are generated, as ProxyConfGen names them explicitly.
func (g *Generator) outputName(templateName string) (string, bool) {
	return tmpl.OutputName(templateName, g.templatePrefix(), g.confPrefix())
}

// checkVirtualHostnames fails when a domain's virtual hostname (or virtual IP
// when set) does not resolve: legacy ProxyConfGen -f
// (ProxyConfGen.fillVarsWithDomainAttrs, mEnforceDNSResolution).
func (g *Generator) checkVirtualHostnames(ctx context.Context, processor *TemplateProcessor) error {
	domains, err := processor.getDomains(ctx)
	if err != nil {
		return err
	}

	for _, d := range domains {
		if d.VirtualHostname == "" {
			continue
		}

		host := d.VirtualHostname
		if d.VirtualIPAddress != "" {
			host = d.VirtualIPAddress
		}

		if err := lookupHostWithTimeout(ctx, host); err != nil {
			return fmt.Errorf("virtual host name %q is not resolvable: %w", d.VirtualHostname, err)
		}
	}

	return nil
}

// lookupHostWithTimeout resolves host, giving up after hostLookupTimeout.
func lookupHostWithTimeout(ctx context.Context, host string) error {
	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()

	_, err := net.DefaultResolver.LookupHost(ctx, host)

	return err
}
