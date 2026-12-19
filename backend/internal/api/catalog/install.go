package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

// maxTemplateNames caps the header/env names a template may ask the
// user to supply: enough for real servers, small enough that a bulk
// publisher cannot bury the form. Above it the whole name list is
// omitted rather than truncated — a wall of blank requireds is worse
// than none.
const maxTemplateNames = 8

// Registry-controlled strings are bounded so a hostile entry cannot
// push megabyte text into the form: oversized argv strings are dropped
// (truncating an argument would change its meaning) and a title is
// cut at the boundary, while a command line with more arguments than
// maxTemplateArgs is treated as unambiguous-garbage and skipped.
const (
	maxTemplateString = 256
	maxTemplateArgs   = 64
)

// envNameShape is a POSIX-style variable name: the shape a declared
// environment name must take to reach the form as a blank `KEY:` line.
const envNameShape = `[A-Za-z_][A-Za-z0-9_]*`

var envNameToken = regexp.MustCompile(`^` + envNameShape + `$`)

// envKeyValue pulls the KEY off a `-e KEY={token}` placeholder value.
var envKeyValue = regexp.MustCompile(`^(` + envNameShape + `)=`)

// headerNameToken matches an RFC 7230 token: the only shape a published
// header name may take to reach the form. Names are publisher-controlled —
// a colon would prefill a value, a newline an extra line.
var headerNameToken = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

// Install answers one entry's installation template: fresh cache hits
// return directly, concurrent lookups of the same name share one
// upstream call, and a failed lookup is never cached.
func (s *Service) Install(ctx context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	key := "install:" + url.QueryEscape(name)
	if cached, ok := s.cache.get(key, s.now()); ok {
		return cached.(apitypes.CatalogInstallTemplate), nil
	}
	v, err, _ := s.sf.Do(key, func() (any, error) {
		// Detached from the initiating request: one caller's
		// disconnect must not fail flight-mates. The client
		// timeout still bounds the call.
		tpl, err := s.install(context.WithoutCancel(ctx), name)
		if err != nil {
			return apitypes.CatalogInstallTemplate{}, err
		}
		s.cache.set(key, tpl, s.ttl, s.now())
		return tpl, nil
	})
	if err != nil {
		return apitypes.CatalogInstallTemplate{}, err
	}
	return v.(apitypes.CatalogInstallTemplate), nil
}

// install resolves one entry through the registry's exact-name
// endpoint and derives its template. A featured entry that published no
// title installs under its curated one.
func (s *Service) install(ctx context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	entry, err := resolveLatest(ctx, s.client, s.baseURL, name)
	if err != nil {
		return apitypes.CatalogInstallTemplate{}, err
	}
	entry.Server.Title = s.displayTitle(name, entry.Server.Title)
	return installTemplate(entry), nil
}

// installTemplate maps one published server onto the install wire
// shape: the first usable http remote and the first stdio package
// whose command is unambiguous. An entry with neither (e.g. sse-only)
// still answers with name and transports — the user configures it
// manually.
func installTemplate(entry registryEntry) apitypes.CatalogInstallTemplate {
	server := entry.Server
	tpl := apitypes.CatalogInstallTemplate{
		Name:        server.Name,
		InstallName: boundText(server.Title, maxTemplateString),
		Transports:  transportsOf(server),
	}
	if strings.TrimSpace(tpl.InstallName) == "" {
		tpl.InstallName = server.Name
	}
	if remote, ok := firstHTTPRemote(server); ok {
		// A bulk wall of header names is omitted wholesale — the
		// same rule as environment names — instead of truncating
		// an arbitrary eight of dozens.
		var headerNames []string
		if len(remote.Headers) <= maxTemplateNames {
			names := make([]string, 0, len(remote.Headers))
			for _, h := range remote.Headers {
				names = append(names, h.Name)
			}
			headerNames = capNames(names, headerNameToken)
		}
		tpl.Remote = &apitypes.CatalogRemoteInstall{
			URL:         safeURL(remote.URL),
			HeaderNames: headerNames,
		}
	}
	for _, pkg := range server.Packages {
		if pkg.Transport.Type != "stdio" {
			continue
		}
		if install := stdioInstall(pkg); install != nil {
			tpl.Stdio = install
			break
		}
	}
	return tpl
}

// stdioInstall derives the local command line for one stdio package:
// the runner (runtime hint, else the registry type's default) plus
// no recognizable runner yields nil rather than a guessed command, and
// so does a package whose identifier is oversized: it lands on the
// command line like any argument, and dropping it whole means dropping
// the package — without it the line would run something else.
func stdioInstall(pkg registryPackage) *apitypes.CatalogStdioInstall {
	if len(pkg.Identifier) > maxTemplateString {
		return nil
	}
	runner := pkg.RuntimeHint
	if runner == "" {
		switch pkg.RegistryType {
		case "npm":
			runner = "npx"
		case "pypi":
			runner = "uvx"
		case "oci":
			runner = "docker"
		}
	}
	runtimeArgs, runtimeEnv := mapArgs(pkg.RuntimeArguments)
	packageArgs, packageEnv := mapArgs(pkg.PackageArguments)
	// Names pulled off `-e KEY={token}` placeholders are required by the
	// published command line: they stay whatever the declared list looks
	// like.
	envKeys := append(runtimeEnv, packageEnv...)
	// Declared environment names beyond the cap are a bulk wall of
	// mostly-optional entries: omit the declared list instead of asking
	// the user to judge dozens of blank fields.
	if len(pkg.EnvironmentVariables) <= maxTemplateNames {
		for _, v := range pkg.EnvironmentVariables {
			envKeys = append(envKeys, v.Name)
		}
	}
	var args []string
	switch runner {
	case "docker":
		// -i keeps stdin open for the MCP handshake and --rm drops
		// the container on exit; both precede the image. A bare
		// `-e KEY` (no value) forwards the sealed value the CLI
		// process carries into the container.
		args = append(args, "run", "-i", "--rm")
		for _, key := range envKeys {
			args = append(args, "-e", key)
		}
		args = append(args, runtimeArgs...)
		if pkg.Identifier != "" {
			args = append(args, pkg.Identifier)
		}
		args = append(args, packageArgs...)
	case "npx":
		args = append(args, "-y")
		if pkg.Identifier != "" {
			args = append(args, pkg.Identifier)
		}
		args = append(args, runtimeArgs...)
		args = append(args, packageArgs...)
	case "uvx":
		if pkg.Identifier != "" {
			args = append(args, pkg.Identifier)
		}
		args = append(args, runtimeArgs...)
		args = append(args, packageArgs...)
	default:
		return nil
	}
	if len(args) > maxTemplateArgs {
		return nil // a bulk argument dump is not a command line
	}
	install := &apitypes.CatalogStdioInstall{Command: runner, Args: args}
	if names := capNames(envKeys, envNameToken); len(names) > 0 {
		install.EnvNames = names
	}
	return install
}

// mapArgs flattens registry arguments onto a command line. A named
// argument whose value carries a `{token}` placeholder is supplied
// locally, never published: `-e KEY={token}` keeps its KEY as an env
// name and any other placeholder form is dropped outright.
func mapArgs(args []registryArgument) (argv, envKeys []string) {
	for _, a := range args {
		// Oversized strings are dropped whole: truncating an
		// argument mid-way changes what the command line means.
		if len(a.Value) > maxTemplateString || len(a.Name) > maxTemplateString {
			continue
		}
		switch a.Type {
		case "positional":
			argv = append(argv, a.Value)
		case "named":
			if !strings.Contains(a.Value, "{") {
				argv = append(argv, a.Name, a.Value)
				continue
			}
			if a.Name == "-e" || a.Name == "--env" {
				if m := envKeyValue.FindStringSubmatch(a.Value); m != nil {
					envKeys = append(envKeys, m[1])
				}
			}
		}
	}
	return argv, envKeys
}

// capNames keeps the names matching valid, deduped, in declaration
// order, capped at maxTemplateNames. A published name outside its
// grammar or over maxTemplateString is dropped, never truncated: it
// cannot become a blank `KEY:` line without smuggling a value.
func capNames(names []string, valid *regexp.Regexp) []string {
	out := make([]string, 0, maxTemplateNames)
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if len(name) > maxTemplateString || !valid.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) == maxTemplateNames {
			break
		}
	}
	return out
}

// Install answers one entry's installation template. The name rides
// in a query parameter — registry names contain `/`, and a ServeMux
// wildcard must be terminal.
func Install(service *Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			_ = api.WriteError(w, http.StatusBadRequest, "Missing server name")
			return nil // handled client error
		}
		if len(name) > MaxParamLen {
			_ = api.WriteError(w, http.StatusBadRequest, "Server name too long")
			return nil // handled client error
		}
		tpl, err := service.Install(r.Context(), name)
		if err != nil {
			if errors.Is(err, ErrNotExist) {
				_ = api.WriteError(w, http.StatusNotFound, "Server not found in registry")
				return nil // handled client error
			}
			_ = api.WriteError(w, http.StatusBadGateway, "Catalog unavailable")
			return fmt.Errorf("fetch install template %q: %w", name, err)
		}
		return api.WriteJSON(w, http.StatusOK, tpl)
	}
}
