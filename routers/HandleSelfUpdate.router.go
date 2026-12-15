package routers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/env"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/registry"
	"github.com/aidenappl/lattice-api/responder"
	"gopkg.in/yaml.v3"
)

// safeServiceName validates that a Docker service name contains only safe characters.
var safeServiceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func composeFilePath() string    { return filepath.Join(env.DockerComposeDir, "docker-compose.yml") }
func composeEnvFilePath() string { return filepath.Join(env.DockerComposeDir, ".env") }

// composeArgs builds a `docker compose` invocation against the deployment's
// compose file.
//
// Every invocation passes the same --env-file. The pull used to omit it while
// the recreate passed it, which meant a compose file interpolating something
// like ${REGISTRY_URL} could resolve a different image for each step.
func composeArgs(extra ...string) []string {
	args := []string{"compose", "-f", composeFilePath(), "--env-file", composeEnvFilePath()}
	return append(args, extra...)
}

// serviceImageRef returns the image reference compose resolves for a service,
// with ${VAR} interpolation already applied.
func serviceImageRef(service string, extraEnv []string) (string, error) {
	cmd := exec.Command("docker", composeArgs("config", service)...)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to resolve image for service %q: %w", service, err)
	}
	return imageFromComposeConfig(out, service)
}

// imageFromComposeConfig picks one service's image out of `docker compose
// config` output. It cannot be read line by line: naming a service also emits
// every service it depends on, and lattice-api depends on mariadb, whose image
// sorts first. That is how self-update came to pull mariadb:11 for the API, see
// a "new" image on every run, and never answer "already up to date".
func imageFromComposeConfig(out []byte, service string) (string, error) {
	var cfg struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(out, &cfg); err != nil {
		return "", fmt.Errorf("failed to parse compose config: %w", err)
	}
	svc, ok := cfg.Services[service]
	if !ok || svc.Image == "" {
		return "", fmt.Errorf("compose reported no image for service %q", service)
	}
	return svc.Image, nil
}

// runningImageID returns the image ID the service's running container was
// created from, or "" if the service isn't running or can't be inspected.
func runningImageID(service string, extraEnv []string) string {
	psCmd := exec.Command("docker", composeArgs("ps", "-q", service)...)
	psCmd.Env = append(os.Environ(), extraEnv...)
	psOut, err := psCmd.Output()
	if err != nil {
		return ""
	}
	containerID := strings.TrimSpace(string(psOut))
	if containerID == "" {
		return ""
	}

	inspectCmd := exec.Command("docker", "inspect", "-f", "{{.Image}}", containerID)
	inspectCmd.Env = append(os.Environ(), extraEnv...)
	out, err := inspectCmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// localImageID returns the ID of a locally-present image reference, or "".
func localImageID(ref string, extraEnv []string) string {
	cmd := exec.Command("docker", "image", "inspect", "-f", "{{.Id}}", ref)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// helperContainerRunning reports whether the docker-helper sidecar is up.
//
// The API cannot recreate itself directly — Docker kills every process in the
// container during the stop step — so the recreate is delegated to this sidecar.
// If it isn't running, the recreate silently never happens, which is
// indistinguishable from success unless it's checked up front.
func helperContainerRunning() bool {
	cmd := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", env.DockerHelperContainer)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// pinnedTagHint explains why a pull can be a no-op, when it can.
//
// A reference is pinned if it carries an explicit tag other than latest, or a
// digest. Note that the tag can only live in the final path segment: an earlier
// colon is a registry port, as in registry.example.com:5000/image.
func pinnedTagHint(ref string) string {
	segment := ref
	if idx := strings.LastIndex(ref, "/"); idx != -1 {
		segment = ref[idx+1:]
	}

	// A digest reference is pinned by definition and can never move.
	if strings.Contains(segment, "@") {
		return fmt.Sprintf(
			" This service is pinned to a digest (%q), so pulling can never move it to a newer build — "+
				"edit the image reference in %s and recreate.", ref, composeFilePath())
	}

	idx := strings.LastIndex(segment, ":")
	if idx == -1 {
		// No tag at all means :latest implicitly, which does move.
		return ""
	}
	if tag := segment[idx+1:]; tag == "" || tag == "latest" {
		return ""
	}

	return fmt.Sprintf(
		" The compose file pins this service to %q, so pulling can never move it to a newer build — "+
			"edit the image tag in %s and recreate.", ref, composeFilePath())
}

// serviceTagHint is pinnedTagHint for a service whose tag may come from tagVar.
// When the compose file interpolates that variable, the tag is a deliberate pin
// set through this endpoint, so the hint says how to move it rather than telling
// the operator to hand-edit a file the endpoint already manages.
func serviceTagHint(ref, tagVar string) string {
	hint := pinnedTagHint(ref)
	if hint == "" || strings.Contains(ref, "@") {
		return hint
	}
	if interpolated, err := composeInterpolatesVar(tagVar); err == nil && interpolated {
		return fmt.Sprintf(" Pinned to %q via %s in %s; pass a version to move it (or to roll back).",
			ref, tagVar, composeEnvFilePath())
	}
	return hint
}

// safeImageTag bounds what may be written into the compose env file and then
// interpolated into an image reference.
var safeImageTag = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// requestedVersion returns the target image tag from ?version= or a JSON body
// {"version": "..."}. Empty means "whatever the compose file already resolves
// to", which is the pre-existing behaviour.
func requestedVersion(r *http.Request) string {
	if v := strings.TrimSpace(r.URL.Query().Get("version")); v != "" {
		return v
	}
	var body struct {
		Version string `json:"version"`
	}
	// An absent or unparsable body simply means no target was requested.
	_ = json.NewDecoder(r.Body).Decode(&body)
	return strings.TrimSpace(body.Version)
}

// composeInterpolatesVar reports whether the compose file actually reads the
// given variable.
//
// Without this check a targeted update would write a variable nothing consumes
// and then report success while deploying the same image — the precise failure
// this endpoint exists to stop reporting as success.
func composeInterpolatesVar(varName string) (bool, error) {
	data, err := os.ReadFile(composeFilePath())
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", composeFilePath(), err)
	}
	return composeReadsVar(string(data), varName), nil
}

// composeReadsVar reports whether compose text references varName in any
// interpolation form ($VAR, ${VAR}, ${VAR:-x}, ${VAR?x}, ...). A $$ escape is
// a literal dollar, not a reference, and ${VAR_OTHER} is a different variable.
func composeReadsVar(compose, varName string) bool {
	for _, loc := range envRefPattern.FindAllStringSubmatchIndex(compose, -1) {
		g := submatches(compose, loc)
		if g[1] == varName || g[4] == varName {
			return true
		}
	}
	return false
}

// upsertEnvVar sets key=value in a docker env file, replacing an existing
// assignment in place and otherwise appending.
//
// Pure so the parsing can be tested directly: this rewrites the file that
// determines which image the control plane deploys, and mangling an unrelated
// line could take services down in ways unrelated to the update requested.
func upsertEnvVar(contents []byte, key, value string) []byte {
	assignment := key + "=" + value
	lines := strings.Split(string(contents), "\n")

	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Leave comments and blanks untouched; only a real assignment counts.
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, _, found := strings.Cut(trimmed, "=")
		if !found || strings.TrimSpace(name) != key {
			continue
		}
		lines[i] = assignment
		replaced = true
		break
	}

	if !replaced {
		// Append, keeping exactly one trailing newline.
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		lines = append(lines, assignment, "")
	}

	return []byte(strings.Join(lines, "\n"))
}

// errComposeNotWritable marks a self-update failure caused by the host, not the
// request: the compose directory is mounted read-only (or otherwise unwritable),
// so the version pin cannot be recorded. Handlers report it as a 500.
var errComposeNotWritable = errors.New("compose directory is not writable")

// composeNotWritableHint is appended to every errComposeNotWritable reply.
const composeNotWritableHint = ". The compose directory must be mounted read-write into lattice-api " +
	"(DOCKER_COMPOSE_DIR, e.g. `- /opt/lattice:/compose`, not `:ro`); the env-file rewrite stages a temp file beside .env"

// ComposeDirWritable reports whether dir accepts new files, which is what the
// env-file rewrite needs (temp file + rename in the same directory).
func ComposeDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".lattice-writecheck-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// WarnIfComposeDirReadOnly logs at boot when self-update is configured but the
// compose directory cannot be written. Version pins and rollbacks through
// /admin/update/* fail in that state, and before this check nothing said so
// until someone tried one.
func WarnIfComposeDirReadOnly(ctx context.Context) {
	if env.DockerComposeDir == "" {
		return
	}
	if err := ComposeDirWritable(env.DockerComposeDir); err != nil {
		logger.WarnCtx(ctx, "self-update", "compose directory is not writable; version pins and rollbacks will fail", logger.F{
			"dir":   env.DockerComposeDir,
			"error": err.Error(),
			"fix":   "mount DOCKER_COMPOSE_DIR read-write (drop :ro)",
		})
	}
}

// failUpdate records a failed self-update attempt in the audit log, then replies.
// The audit log is the durable record of every attempt, failed ones included.
// The action is "update_failed", not "update": logAudit mirrors every row to
// Monitor as <resource>.<action>.success, and a failure must not read as one.
func failUpdate(w http.ResponseWriter, r *http.Request, resource string, status int, msg string, err ...error) {
	logAudit(r, "update_failed", resource, nil, strPtr(msg))
	logger.WarnCtx(r.Context(), "self-update", "self-update failed", logger.F{"resource": resource, "status": status, "reason": msg})
	responder.SendError(w, status, msg, err...)
}

// versionErrorStatus maps an applyRequestedVersion error to a reply: 500 when the
// host cannot record the pin, 400 when the request itself was wrong.
func versionErrorStatus(err error) (int, string) {
	if errors.Is(err, errComposeNotWritable) {
		return http.StatusInternalServerError, err.Error() + composeNotWritableHint
	}
	return http.StatusBadRequest, err.Error()
}

// failVersion replies to an applyRequestedVersion error.
func failVersion(w http.ResponseWriter, r *http.Request, resource string, err error) {
	status, msg := versionErrorStatus(err)
	failUpdate(w, r, resource, status, msg, err)
}

// writeComposeTag records the desired image tag in the compose env file.
//
// Written atomically via a temporary file and rename so an interrupted update
// cannot leave the env file that every service reads half-written.
func writeComposeTag(varName, tag string) error {
	path := composeEnvFilePath()

	contents, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("failed to read %s: %w", path, err)
		}
		contents = nil
	}

	updated := upsertEnvVar(contents, varName, tag)

	perm := os.FileMode(0600)
	if info, statErr := os.Stat(path); statErr == nil {
		perm = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".env.lattice-*")
	if err != nil {
		return fmt.Errorf("%w: failed to stage %s: %v", errComposeNotWritable, path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(updated); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close staged %s: %w", path, err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("failed to set permissions on %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("%w: failed to replace %s: %v", errComposeNotWritable, path, err)
	}
	return nil
}

// applyRequestedVersion pins a service to a target tag when one was asked for.
// Returns the tag applied, or "" when the caller requested no specific version.
func applyRequestedVersion(r *http.Request, tagVar, service string) (string, error) {
	target := requestedVersion(r)
	if target == "" {
		return "", nil
	}
	if !safeImageTag.MatchString(target) {
		return "", fmt.Errorf("invalid version %q: expected an image tag such as v1.3.21", target)
	}

	interpolated, err := composeInterpolatesVar(tagVar)
	if err != nil {
		return "", err
	}
	if !interpolated {
		return "", fmt.Errorf(
			"cannot target a version: %s does not interpolate ${%s}. "+
				"Parameterise the image tag (image: .../%s:${%s:-latest}; see AGENTS.md \"Self-update\"), "+
				"or update without a version to pull the tag the compose file already names",
			composeFilePath(), tagVar, service, tagVar)
	}

	if err := verifyTargetTag(service, target); err != nil {
		return "", err
	}

	if err := writeComposeTag(tagVar, target); err != nil {
		return "", err
	}
	return target, nil
}

// errTagNotFound means the requested version is not in the registry. Pinning
// it would only fail at pull time, after the env file was already rewritten
// (lattice-web publishes latest and main-<sha>, never v1.x tags).
var errTagNotFound = errors.New("tag not found in registry")

// tagExists reports whether repo:tag exists in the configured registry. A var
// so tests can stand in for the registry.
var tagExists = func(repo, tag string) (bool, error) {
	base := env.RegistryURL
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	_, err := registry.NewClient(base, env.RegistryUsername, env.RegistryPassword).GetManifestDigest(repo, tag)
	if err == nil {
		return true, nil
	}
	if strings.HasPrefix(err.Error(), "manifest not found") {
		return false, nil
	}
	return false, err
}

// registryRepo splits an image reference such as
// registry.appleby.cloud/lattice-web:latest into its repository
// (lattice-web), when it lives in the configured registry. ok is false for
// any other registry, which this check cannot reach.
func registryRepo(imageRef string) (repo string, ok bool) {
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(env.RegistryURL, "https://"), "http://"), "/")
	if host == "" || !strings.HasPrefix(imageRef, host+"/") {
		return "", false
	}
	repo = strings.TrimPrefix(imageRef, host+"/")
	if i := strings.Index(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i >= 0 && !strings.Contains(repo[i:], "/") {
		repo = repo[:i]
	}
	return repo, repo != ""
}

// verifyTargetTag refuses a version whose image is not in the registry, before
// anything is pinned. When the registry can't be asked (other registry, no
// credentials, unreachable) it logs and lets the pull decide.
func verifyTargetTag(service, tag string) error {
	ref, err := serviceImageRef(service, nil)
	if err != nil {
		return nil
	}
	return checkTargetTag(ref, service, tag)
}

// checkTargetTag is verifyTargetTag once the service's image reference is known.
func checkTargetTag(ref, service, tag string) error {
	repo, ok := registryRepo(ref)
	if !ok || env.RegistryUsername == "" || env.RegistryPassword == "" {
		return nil
	}
	exists, err := tagExists(repo, tag)
	if err != nil {
		logger.Warn("self-update", "could not verify target tag; pulling anyway", logger.F{"repo": repo, "tag": tag, "error": err.Error()})
		return nil
	}
	if !exists {
		return fmt.Errorf("%w: %s:%s. Nothing was changed. List the published tags with GET /admin/registries/{id}/tags?repo=%s, "+
			"or update without a version to pull %s's current tag", errTagNotFound, repo, tag, repo, service)
	}
	return nil
}

func HandleUpdateAPI(w http.ResponseWriter, r *http.Request) {
	if env.DockerComposeDir == "" {
		failUpdate(w, r, "api", http.StatusBadRequest, "self-update not configured: DOCKER_COMPOSE_DIR is not set")
		return
	}

	// Validate service name and compose dir to prevent command injection
	if !safeServiceName.MatchString(env.APIServiceName) {
		failUpdate(w, r, "api", http.StatusInternalServerError, "invalid API_SERVICE_NAME configuration", fmt.Errorf("API_SERVICE_NAME %q is not a valid service name", env.APIServiceName))
		return
	}
	if !filepath.IsAbs(env.DockerComposeDir) {
		failUpdate(w, r, "api", http.StatusInternalServerError, "DOCKER_COMPOSE_DIR must be an absolute path", fmt.Errorf("DOCKER_COMPOSE_DIR %q is not absolute", env.DockerComposeDir))
		return
	}

	service := env.APIServiceName
	// force=true recreates even when the image hasn't changed, which is what you
	// want after editing environment variables rather than the image tag.
	force := r.URL.Query().Get("force") == "true"

	// An explicit target version pins the tag in the compose env file before
	// anything is resolved, so the pull, the comparison and the recreate all
	// agree on which image is wanted. Rolling back is the same call with an
	// older tag.
	pinnedTo, err := applyRequestedVersion(r, env.APITagEnvVar, env.APIServiceName)
	if err != nil {
		failVersion(w, r, "api", err)
		return
	}

	extraEnv, cleanup, err := registryAuthEnv()
	if err != nil {
		failUpdate(w, r, "api", http.StatusInternalServerError, "failed to prepare registry credentials", err)
		return
	}
	defer cleanup()

	imageRef, err := serviceImageRef(service, extraEnv)
	if err != nil {
		failUpdate(w, r, "api", http.StatusInternalServerError, "failed to resolve service image", err)
		return
	}

	// What the running container was built from, before we pull anything.
	previousImageID := runningImageID(service, extraEnv)

	// Pull latest image synchronously so we can report failures.
	pullCmd := exec.Command("docker", composeArgs("pull", service)...)
	pullCmd.Env = append(os.Environ(), extraEnv...)
	pullOut, err := pullCmd.CombinedOutput()
	if err != nil {
		failUpdate(w, r, "api", http.StatusInternalServerError, fmt.Sprintf("failed to pull API image: %v — %s", err, string(pullOut)), err)
		return
	}

	pulledImageID := localImageID(imageRef, extraEnv)

	// If the pull resolved to the image already running, recreating achieves
	// nothing. Saying so is the whole point: this endpoint used to report
	// "pull complete, restarting" either way, so an update that could never
	// change the version was indistinguishable from one that did — and the
	// obvious response was to run it again.
	apiHint := serviceTagHint(imageRef, env.APITagEnvVar)
	if !force && previousImageID != "" && pulledImageID != "" && previousImageID == pulledImageID {
		detail := fmt.Sprintf("no-op: already running %s", imageRef)
		logAudit(r, "update", "api", nil, strPtr(detail))
		responder.New(w, map[string]any{
			"service":     service,
			"image":       imageRef,
			"image_id":    pulledImageID,
			"status":      "already up to date",
			"recreated":   false,
			"pinned":      apiHint != "",
			"hint":        strings.TrimSpace(apiHint),
			"force_param": "append ?force=true to recreate anyway (e.g. after an env change)",
			"pinned_to":   pinnedTo,
		}, "API is already running the image this service resolves to — nothing to do."+apiHint)
		return
	}

	// The recreate is delegated to the helper sidecar, so a missing helper means
	// the recreate silently never runs. Check before claiming success.
	if !helperContainerRunning() {
		failUpdate(w, r, "api", http.StatusInternalServerError, fmt.Sprintf(
			"cannot recreate the API container: helper container %q is not running. "+
				"The API cannot recreate itself directly, so the new image is pulled but cannot be applied. "+
				"Start the helper, or recreate manually: cd %s && docker compose up -d --force-recreate %s",
			env.DockerHelperContainer, env.DockerComposeDir, service),
			fmt.Errorf("helper container %q is not running", env.DockerHelperContainer))
		return
	}

	detail := fmt.Sprintf("recreating with %s", imageRef)
	if previousImageID != "" && pulledImageID != "" {
		detail = fmt.Sprintf("recreating with %s (%s -> %s)",
			imageRef, shortImageID(previousImageID), shortImageID(pulledImageID))
	}
	logAudit(r, "update", "api", nil, strPtr(detail))

	// Respond immediately before we trigger the recreate.
	responder.New(w, map[string]any{
		"service":        service,
		"image":          imageRef,
		"previous_image": shortImageID(previousImageID),
		"new_image":      shortImageID(pulledImageID),
		"status":         "pull complete, restarting",
		"recreated":      true,
		"pinned_to":      pinnedTo,
	}, "API update in progress — container will restart momentarily")

	// Flush the response before the container is replaced.
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	// Recreate the API container with the newly-pulled image.
	//
	// We cannot run the recreate command inside this container: Docker kills all
	// processes in the container (including this goroutine) as part of the stop
	// step, so create/start never execute.
	//
	// We also cannot use `docker run --rm -d docker:cli ...` because that image
	// may not be cached at update time.
	//
	// Solution: exec into the persistent docker-helper sidecar, which runs
	// docker:cli with the socket and compose dir mounted and is immune to this
	// container's lifecycle. `docker exec` without -d means the exec session
	// is attached, but the process inside the helper container continues even if
	// this container dies before the command finishes.
	ctx := context.WithoutCancel(r.Context())
	go func() {
		defer logger.Recover("self-update.exec")
		time.Sleep(2 * time.Second)
		args := append([]string{"exec", env.DockerHelperContainer, "docker"},
			composeArgs("up", "-d", "--force-recreate", "--no-deps", "--pull", "never", service)...)
		execCmd := exec.Command("docker", args...)
		if out, err := execCmd.CombinedOutput(); err != nil {
			// An error here is expected if this container was killed before exec
			// returned — the compose command in the helper continues regardless.
			// Anything else is a genuine failure, but the response has already
			// gone out, so the audit entry above is the durable record that an
			// attempt was made.
			logger.WarnCtx(ctx, "self-update", "API self-update exec returned an error (expected when this container is replaced before exec returns)", logger.F{"error": err, "output": string(out)})
		} else {
			logger.InfoCtx(ctx, "self-update", "API self-update exec completed", logger.F{"output": string(out)})
		}
	}()
}

func HandleUpdateWeb(w http.ResponseWriter, r *http.Request) {
	if env.DockerComposeDir == "" {
		failUpdate(w, r, "web", http.StatusBadRequest, "self-update not configured: DOCKER_COMPOSE_DIR is not set")
		return
	}

	if !safeServiceName.MatchString(env.WebServiceName) {
		failUpdate(w, r, "web", http.StatusInternalServerError, "invalid WEB_SERVICE_NAME configuration", fmt.Errorf("WEB_SERVICE_NAME %q is not a valid service name", env.WebServiceName))
		return
	}
	if !filepath.IsAbs(env.DockerComposeDir) {
		failUpdate(w, r, "web", http.StatusInternalServerError, "DOCKER_COMPOSE_DIR must be an absolute path", fmt.Errorf("DOCKER_COMPOSE_DIR %q is not absolute", env.DockerComposeDir))
		return
	}

	service := env.WebServiceName
	force := r.URL.Query().Get("force") == "true"

	pinnedTo, err := applyRequestedVersion(r, env.WebTagEnvVar, env.WebServiceName)
	if err != nil {
		failVersion(w, r, "web", err)
		return
	}

	extraEnv, cleanup, err := registryAuthEnv()
	if err != nil {
		failUpdate(w, r, "web", http.StatusInternalServerError, "failed to prepare registry credentials", err)
		return
	}
	defer cleanup()

	imageRef, err := serviceImageRef(service, extraEnv)
	if err != nil {
		failUpdate(w, r, "web", http.StatusInternalServerError, "failed to resolve service image", err)
		return
	}

	previousImageID := runningImageID(service, extraEnv)

	// Pull latest image
	pullCmd := exec.Command("docker", composeArgs("pull", service)...)
	pullCmd.Env = append(os.Environ(), extraEnv...)
	pullOut, err := pullCmd.CombinedOutput()
	if err != nil {
		failUpdate(w, r, "web", http.StatusInternalServerError, fmt.Sprintf("failed to pull Web image: %v — %s", err, string(pullOut)), err)
		return
	}

	pulledImageID := localImageID(imageRef, extraEnv)

	webHint := serviceTagHint(imageRef, env.WebTagEnvVar)
	if !force && previousImageID != "" && pulledImageID != "" && previousImageID == pulledImageID {
		detail := fmt.Sprintf("no-op: already running %s", imageRef)
		logAudit(r, "update", "web", nil, strPtr(detail))
		responder.New(w, map[string]any{
			"service":   service,
			"image":     imageRef,
			"image_id":  pulledImageID,
			"status":    "already up to date",
			"recreated": false,
			"pinned":    webHint != "",
			"hint":      strings.TrimSpace(webHint),
			"pinned_to": pinnedTo,
		}, "Web is already running the image this service resolves to — nothing to do."+webHint)
		return
	}

	// Recreate the web container — API stays running so we can respond, which
	// means unlike the API path this failure is reported directly.
	upCmd := exec.Command("docker", composeArgs("up", "-d", "--force-recreate", service)...)
	upCmd.Env = append(os.Environ(), extraEnv...)
	upOut, err := upCmd.CombinedOutput()
	if err != nil {
		failUpdate(w, r, "web", http.StatusInternalServerError, fmt.Sprintf("failed to recreate Web container: %v — %s", err, string(upOut)), err)
		return
	}

	logAudit(r, "update", "web", nil, strPtr(fmt.Sprintf("recreated with %s", imageRef)))
	responder.New(w, map[string]any{
		"service":        service,
		"image":          imageRef,
		"previous_image": shortImageID(previousImageID),
		"new_image":      shortImageID(pulledImageID),
		"recreated":      true,
		"pinned_to":      pinnedTo,
	}, "Web update triggered successfully")
}

// shortImageID trims a sha256:... image ID to something readable, and passes
// through anything that doesn't look like one.
func shortImageID(id string) string {
	trimmed := strings.TrimPrefix(id, "sha256:")
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

// registryAuthEnv writes registry credentials into /root/.docker/config.json
// (which is bind-mounted from the host, so the host Docker daemon can read it)
// and returns a cleanup function that restores the previous config.
// If credentials are not configured it is a no-op.
func registryAuthEnv() (extraEnv []string, cleanup func(), err error) {
	cleanup = func() {}
	if env.RegistryURL == "" || env.RegistryUsername == "" || env.RegistryPassword == "" {
		return
	}

	auth := base64.StdEncoding.EncodeToString([]byte(env.RegistryUsername + ":" + env.RegistryPassword))
	configJSON := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, env.RegistryURL, auth)

	configDir := "/root/.docker"
	configPath := filepath.Join(configDir, "config.json")

	if err = os.MkdirAll(configDir, 0700); err != nil {
		return nil, func() {}, fmt.Errorf("failed to create docker config dir: %w", err)
	}

	// Back up any existing config so we can restore it.
	existing, readErr := os.ReadFile(configPath)

	if err = os.WriteFile(configPath, []byte(configJSON), 0600); err != nil {
		return nil, func() {}, fmt.Errorf("failed to write docker config: %w", err)
	}

	cleanup = func() {
		if readErr == nil {
			_ = os.WriteFile(configPath, existing, 0600)
		} else {
			_ = os.Remove(configPath)
		}
	}
	return
}
