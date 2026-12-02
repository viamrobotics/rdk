package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/pkg/errors"
	"github.com/urfave/cli/v3"
	"go.uber.org/multierr"
	"go.uber.org/zap"
	buildpb "go.viam.com/api/app/build/v1"
	v1 "go.viam.com/api/app/packages/v1"
	apppb "go.viam.com/api/app/v1"
	goutils "go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"golang.org/x/exp/maps"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	"go.viam.com/rdk/utils"
)

type jobStatus string

const (
	// In other places in the codebase, "unspecified" fits the established code patterns,
	// however, "Unknown" is more obvious to the user that their build is in an error / strange state.
	jobStatusUnspecified jobStatus = "Unknown"
	// In other places in the codebase, "in progress" fits the established code patterns,
	// however, in the cli, we want this to be a single word so that it is easier
	// to use unix tools on the output.
	jobStatusInProgress jobStatus = "Building"
	jobStatusFailed     jobStatus = "Failed"
	jobStatusDone       jobStatus = "Done"

	builderDefault = "default"
)

var moduleBuildPollingInterval = 2 * time.Second

// githubGet issues an authenticated GET to GitHub's REST API. accept overrides the Accept
// header when non-empty. The caller owns resp.Body.
func githubGet(ctx context.Context, apiURL, token, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return http.DefaultClient.Do(req)
}

// githubRefExists calls GitHub's REST commits API to check whether a ref
// (branch, tag, or commit SHA) exists in a repo
var githubRefExists = func(ctx context.Context, owner, repo, ref, token string) (bool, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/commits/%s", owner, repo, ref)
	resp, err := githubGet(ctx, apiURL, token, "")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close() //nolint:errcheck
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return false, nil
	default:
		return false, fmt.Errorf("unexpected status %d from github api", resp.StatusCode)
	}
}

// parseGitHubRepo extracts owner and repo from an https://github.com/owner/repo
// URL. If it fails to parse, it might be formatted non-uniformly, so we try the build action anyways.
func parseGitHubRepo(repoURL string) (owner, repo string, ok bool, err error) {
	u, parseErr := url.Parse(repoURL)
	// not a github link: skip validation, the build action may still succeed on a non-github host
	if parseErr != nil || u.Host != "github.com" {
		return "", "", false, nil //nolint:nilerr
	}
	// strip leading / from path and then get first three parts (owner, repo, path)
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 3)
	// github url but missing owner/repo: the cloud build will definitely fail, so hard-fail early
	if len(parts) < 2 || parts[1] == "" {
		return "", "", false, fmt.Errorf(
			"meta.json url %q is missing the repo path (expected https://github.com/<owner>/<repo>)", repoURL,
		)
	}
	return parts[0], strings.TrimSuffix(parts[1], ".git"), true, nil
}

// githubFetchManifest fetches and parses a module manifest from a repo at a given ref.
var githubFetchManifest = func(ctx context.Context, owner, repo, ref, manifestPath, token string) (ModuleManifest, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s?ref=%s",
		owner, repo, manifestPath, url.QueryEscape(ref))
	// the raw media type returns the file body directly rather than base64-wrapped JSON
	resp, err := githubGet(ctx, apiURL, token, "application/vnd.github.raw+json")
	if err != nil {
		return ModuleManifest{}, err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return ModuleManifest{}, fmt.Errorf("unexpected status %d from github api", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ModuleManifest{}, err
	}
	return parseManifest(body)
}

// validateWindowsCloudBuild guards Windows cloud builds that can't produce a usable module:
// Windows Python is never supported, and Windows Go needs models populated. For Go, if other
// platforms are also targeted it warns instead of failing so those still build.
func (c *viamClient) validateWindowsCloudBuild(
	ctx context.Context, cmd *cli.Command, manifest *ModuleManifest, repoURL, ref, workdir, token string, platforms []string,
) error {
	if !slices.ContainsFunc(platforms, func(p string) bool { return strings.HasPrefix(p, "windows/") }) {
		return nil
	}
	// generated Python modules use a "dist/" entrypoint, Go "bin/", so Go never matches here.
	if strings.HasPrefix(manifest.Entrypoint, "dist/") {
		return errors.New("cloud build is not supported for Windows Python modules.\n" +
			"Build locally with 'viam module build local' and upload with 'viam module upload'")
	}
	owner, repo, ok, err := parseGitHubRepo(repoURL)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	gArgs := parseStructFromCtx[globalArgs](cmd)
	repoPath := strings.TrimPrefix(path.Join(workdir, defaultManifestFilename), "/")
	remote, err := githubFetchManifest(ctx, owner, repo, ref, repoPath, token)
	if err != nil {
		debugf(cmd.Root().ErrWriter, gArgs.Debug,
			"could not fetch %s from %s@%s to validate models: %v — proceeding anyway", defaultManifestFilename, repoURL, ref, err)
		return nil
	}
	// circle-build only auto-detects models when the field is absent, so a present-but-unpopulated
	// model ships as-is; require at least one entry with a non-empty model.
	if !slices.ContainsFunc(remote.Models, func(m ModuleComponent) bool { return m.Model != "" }) {
		msg := "models must be populated for a Windows Go cloud build.\n" +
			"Run 'viam module update-models', commit the updated meta.json to your repo, then re-run the build"
		// with other targets present, warn instead of failing so those still build
		if len(platforms) > 1 {
			printf(cmd.Root().ErrWriter, "Warning: %s", msg)
			return nil
		}
		return errors.New(msg)
	}
	return nil
}

// validateRefExists checks that ref exists on the remote at repoURL before a
// cloud build is started, and only stops the build if the ref can be proven to not exist, or
// else it will go through to with the build attempt (like with non-github links)
func (c *viamClient) validateRefExists(ctx context.Context, cmd *cli.Command, repoURL, ref, token string) error {
	owner, repo, ok, err := parseGitHubRepo(repoURL)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	exists, err := githubRefExists(ctx, owner, repo, ref, token)
	if err != nil {
		gArgs := parseStructFromCtx[globalArgs](cmd)
		debugf(cmd.Root().ErrWriter, gArgs.Debug,
			"could not verify ref %q on %s: %v — proceeding anyway", ref, repoURL, err)
		return nil
	}
	if !exists {
		if token == "" {
			return fmt.Errorf("ref %q not found on %s (if this is a private repo, pass a token with --token)", ref, repoURL)
		}
		return fmt.Errorf("ref %q not found on %s", ref, repoURL)
	}
	return nil
}

type moduleBuildStartArgs struct {
	Module     string
	Version    string
	Ref        string
	Token      string
	Workdir    string
	Platforms  []string
	Builder    string
	FromSource bool
	Path       string
	Wait       bool
	NoProgress bool
}

// ModuleBuildStartAction starts a cloud build.
func ModuleBuildStartAction(ctx context.Context, cmd *cli.Command, args moduleBuildStartArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	_, err = c.moduleBuildStartAction(ctx, cmd, args)
	return err
}

func (c *viamClient) moduleBuildStartForRepo(
	ctx context.Context, cmd *cli.Command, args moduleBuildStartArgs, manifest *ModuleManifest, repo string,
) (string, error) {
	version := args.Version
	if manifest.Build == nil || manifest.Build.Build == "" {
		return "", errors.New("your meta.json cannot have an empty build step. See 'viam module build --help' for more information")
	}

	// Clean the version argument to ensure compatibility with github tag standards
	version = strings.TrimPrefix(version, "v")

	var platforms []string
	if len(args.Platforms) > 0 {
		platforms = args.Platforms
	} else if len(manifest.Build.Arch) > 0 {
		platforms = manifest.Build.Arch
	} else {
		platforms = defaultBuildInfo.Arch
	}

	gitRef := args.Ref
	token := args.Token
	workdir := args.Workdir
	if err := c.validateWindowsCloudBuild(ctx, cmd, manifest, repo, gitRef, workdir, token, platforms); err != nil {
		return "", err
	}
	req := buildpb.StartBuildRequest{
		Repo:          repo,
		Ref:           &gitRef,
		Platforms:     platforms,
		ModuleId:      manifest.ModuleID,
		ModuleVersion: version,
		Token:         &token,
		Workdir:       &workdir,
		Distro:        &manifest.Build.Distro,
	}
	if args.Builder != "" && args.Builder != builderDefault {
		req.Builder = &args.Builder
	}
	res, err := c.buildClient.StartBuild(ctx, &req)
	if err != nil {
		return "", err
	}
	if msg := res.GetBuilderFallbackMessage(); msg != "" {
		printf(cmd.Root().ErrWriter, "Warning: %s", msg)
	}
	// Print to stderr so that stdout only contains the buildID, which is parsed by the build-action.
	// See https://github.com/viamrobotics/build-action/blob/main/src/index.js
	printf(cmd.Root().ErrWriter, "Build started, follow the logs with:")
	printf(cmd.Root().ErrWriter, "	viam module build logs --id %s", res.BuildId)
	printf(cmd.Root().Writer, res.BuildId)
	return res.BuildId, nil
}

func (c *viamClient) moduleBuildStartAction(ctx context.Context, cmd *cli.Command, args moduleBuildStartArgs) (string, error) {
	if args.FromSource {
		return c.moduleBuildStartFromSource(ctx, cmd, args)
	}

	manifestPath := args.Module
	if !filepath.IsAbs(manifestPath) {
		manifestPath = filepath.Join(args.Workdir, args.Module)
	}
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return "", err
	}

	if manifest.URL == "" {
		return "", errors.New("meta.json must have a url field set in order to start a cloud build. " +
			"Ex: 'https://github.com/your-username/your-repo'")
	}

	if err := c.validateRefExists(ctx, cmd, manifest.URL, args.Ref, args.Token); err != nil {
		return "", err
	}

	return c.moduleBuildStartForRepo(ctx, cmd, args, &manifest, manifest.URL)
}

type moduleBuildLocalArgs struct {
	Module string
}

// ModuleBuildLocalAction runs the module's build commands locally.
func ModuleBuildLocalAction(ctx context.Context, cmd *cli.Command, args moduleBuildLocalArgs) error {
	manifestPath := args.Module
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return err
	}
	return moduleBuildLocalAction(ctx, cmd, &manifest, nil)
}

func moduleBuildLocalAction(ctx context.Context, cmd *cli.Command, manifest *ModuleManifest, environment map[string]string) error {
	if manifest.Build == nil || manifest.Build.Build == "" {
		return errors.New("your meta.json cannot have an empty build step. See 'viam module build --help' for more information")
	}
	infof(cmd.Root().Writer, "Starting build")

	// Use cmd.exe on Windows, bash on Unix-like systems
	shellName := "bash"
	shellFlag := "-c"
	if runtime.GOOS == osWindows {
		shellName = "cmd.exe"
		shellFlag = "/C"
	}

	// Build environment slice from map, inheriting current environment
	env := os.Environ()
	for k, v := range environment {
		env = append(env, k+"="+v)
	}

	if manifest.Build.Setup != "" {
		infof(cmd.Root().Writer, "Starting setup step: %q", manifest.Build.Setup)
		//nolint:gosec // user-provided build commands from meta.json are intentionally executed
		setupCmd := exec.CommandContext(ctx, shellName, shellFlag, manifest.Build.Setup)
		setupCmd.Env = env
		setupCmd.Stdout = cmd.Root().Writer
		setupCmd.Stderr = cmd.Root().Writer
		if err := setupCmd.Run(); err != nil {
			return err
		}
	}
	infof(cmd.Root().Writer, "Starting build step: %q", manifest.Build.Build)
	//nolint:gosec // user-provided build commands from meta.json are intentionally executed
	buildCmd := exec.CommandContext(ctx, shellName, shellFlag, manifest.Build.Build)
	buildCmd.Env = env
	buildCmd.Stdout = cmd.Root().Writer
	buildCmd.Stderr = cmd.Root().Writer
	if err := buildCmd.Run(); err != nil {
		return err
	}
	infof(cmd.Root().Writer, "Completed build")
	return nil
}

type moduleBuildListArgs struct {
	Module string
	Count  int
	ID     string
}

// ModuleBuildListAction lists the module's build jobs.
func ModuleBuildListAction(ctx context.Context, cmd *cli.Command, args moduleBuildListArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return c.moduleBuildListAction(ctx, cmd, args)
}

func (c *viamClient) moduleBuildListAction(ctx context.Context, cmd *cli.Command, args moduleBuildListArgs) error {
	buildIDFilter := args.ID
	var moduleIDFilter string
	// Fall back on the module manifest if build id is not present.
	if buildIDFilter == "" {
		manifestPath := args.Module
		manifest, err := loadManifest(manifestPath)
		if err != nil {
			return err
		}
		moduleID, err := parseModuleID(manifest.ModuleID)
		if err != nil {
			return err
		}
		moduleIDFilter = moduleID.String()
	}
	var numberOfJobsToReturn *int32
	if args.Count != 0 {
		count := int32(args.Count)
		numberOfJobsToReturn = &count
	}

	var buildID *string
	if buildIDFilter != "" {
		buildID = &buildIDFilter
	}

	jobs, err := c.listModuleBuildJobs(ctx, moduleIDFilter, numberOfJobsToReturn, buildID)
	if err != nil {
		return err
	}
	// table format rules:
	// minwidth, tabwidth, padding int, padchar byte, flags uint
	w := tabwriter.NewWriter(cmd.Root().Writer, 5, 4, 1, ' ', 0)
	tableFormat := "%s\t%s\t%s\t%s\t%s\n"
	fmt.Fprintf(w, tableFormat, "ID", "PLATFORM", "STATUS", "VERSION", "TIME") //nolint:errcheck
	for _, job := range jobs.Jobs {
		fmt.Fprintf(w, //nolint:errcheck
			tableFormat,
			job.BuildId,
			job.Platform,
			jobStatusFromProto(job.Status),
			job.Version,
			job.StartTime.AsTime().Format(time.RFC3339))
	}
	// the table is not printed to stdout until the tabwriter is flushed
	//nolint: errcheck
	w.Flush()
	return nil
}

// anyFailed returns a useful error based on which platforms failed, or nil if all good.
func buildError(statuses map[string]jobStatus) error {
	failedPlatforms := utils.FilterMap(
		statuses,
		func(_ string, s jobStatus) bool { return s != jobStatusDone },
	)
	if len(failedPlatforms) == 0 {
		return nil
	}
	return fmt.Errorf("some platforms failed to build: %s", strings.Join(maps.Keys(failedPlatforms), ", "))
}

type moduleBuildLogsArgs struct {
	ID        string
	Platform  string
	Wait      bool
	GroupLogs bool
}

// ModuleBuildLogsAction retrieves the logs for a specific build step.
func ModuleBuildLogsAction(ctx context.Context, cmd *cli.Command, args moduleBuildLogsArgs) error {
	buildID := args.ID
	platform := args.Platform
	shouldWait := args.Wait
	groupLogs := args.GroupLogs

	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	var statuses map[string]jobStatus
	if shouldWait {
		statuses, err = client.waitForBuildToFinish(ctx, buildID, platform, nil)
		if err != nil {
			return err
		}
	}
	if platform != "" {
		if err := client.printModuleBuildLogs(ctx, buildID, platform); err != nil {
			return err
		}
	} else {
		platforms, err := client.getPlatformsForModuleBuild(ctx, buildID)
		if err != nil {
			return err
		}
		var combinedErr error
		for _, platform := range platforms {
			if groupLogs {
				statusEmoji := "❓"
				switch statuses[platform] { //nolint: exhaustive
				case jobStatusDone:
					statusEmoji = "✅"
				case jobStatusFailed:
					statusEmoji = "❌"
				}
				printf(os.Stdout, "::group::{%s %s}", statusEmoji, platform)
			}
			infof(cmd.Root().Writer, "Logs for %q", platform)
			err := client.printModuleBuildLogs(ctx, buildID, platform)
			if err != nil {
				combinedErr = multierr.Combine(combinedErr, client.printModuleBuildLogs(ctx, buildID, platform))
			}
			if groupLogs {
				printf(os.Stdout, "::endgroup::")
			}
		}
		if combinedErr != nil {
			return combinedErr
		}
	}

	if err := buildError(statuses); err != nil {
		return err
	}
	return nil
}

type moduleBuildLinkRepoArgs struct {
	OAuthLink string
	Module    string
	Repo      string
}

// ModuleBuildLinkRepoAction links a github repo to your module.
func ModuleBuildLinkRepoAction(ctx context.Context, cmd *cli.Command, args moduleBuildLinkRepoArgs) error {
	linkID := args.OAuthLink
	moduleID := args.Module
	repo := args.Repo

	if moduleID == "" {
		manifest, err := loadManifestOrNil(defaultManifestFilename)
		if err != nil {
			return fmt.Errorf("this command needs a module ID from either %s flag or valid %s", moduleFlagPath, defaultManifestFilename)
		}
		moduleID = manifest.ModuleID
		infof(cmd.Root().ErrWriter, "using module ID %s from %s", moduleID, defaultManifestFilename)
	}

	if repo == "" {
		//nolint: noctx
		remoteURL, err := exec.Command("git", "config", "--get", "remote.origin.url").Output()
		if err != nil {
			return fmt.Errorf("no %s provided and unable to get git remote from current directory", moduleBuildFlagRepo)
		}
		parsed, err := url.Parse(strings.Trim(string(remoteURL), "\n "))
		if err != nil {
			return errors.Wrapf(err, "couldn't parse git remote %s; fix or use %s flag", remoteURL, moduleBuildFlagRepo)
		}
		if parsed.Host != "github.com" {
			return fmt.Errorf("can't use non-github git remote %s. To force this, use the %s flag", parsed.Host, moduleBuildFlagRepo)
		}
		repo = strings.Trim(parsed.Path, "/")
		infof(cmd.Root().ErrWriter, "using repo %s from current folder", repo)
	}

	req := buildpb.LinkRepoRequest{
		Link: &buildpb.RepoLink{
			OauthAppLinkId: linkID,
			Repo:           repo,
		},
	}
	var found bool
	req.Link.OrgId, req.Link.ModuleName, found = strings.Cut(moduleID, ":")
	if !found {
		return fmt.Errorf("the given module ID '%s' isn't of the form org:name", moduleID)
	}

	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	res, err := client.buildClient.LinkRepo(ctx, &req)
	if err != nil {
		return err
	}
	infof(cmd.Root().Writer, "Successfully created link with ID %s", res.RepoLinkId)
	return nil
}

func (c *viamClient) printModuleBuildLogs(ctx context.Context, buildID, platform string) error {
	logsReq := &buildpb.GetLogsRequest{
		BuildId:  buildID,
		Platform: platform,
	}

	stream, err := c.buildClient.GetLogs(ctx, logsReq)
	if err != nil {
		return err
	}
	lastBuildStep := ""
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if lastBuildStep != log.BuildStep {
			infof(c.c.Root().Writer, log.BuildStep)
			lastBuildStep = log.BuildStep
		}
		fmt.Fprint(c.c.Root().Writer, log.Data) //nolint:errcheck // data is already formatted with newlines
	}

	return nil
}

func (c *viamClient) listModuleBuildJobs(
	ctx context.Context, moduleIDFilter string, count *int32, buildIDFilter *string,
) (*buildpb.ListJobsResponse, error) {
	req := buildpb.ListJobsRequest{
		ModuleId:      moduleIDFilter,
		MaxJobsLength: count,
		BuildId:       buildIDFilter,
	}
	return c.buildClient.ListJobs(ctx, &req)
}

// waitForBuildToFinish calls listModuleBuildJobs every moduleBuildPollingInterval
// Will wait until the status of the specified job is DONE or FAILED
// if platform is empty, it waits for all jobs associated with the ID.
// If pm is not nil, it will show progress spinners for each build step.
func (c *viamClient) waitForBuildToFinish(
	ctx context.Context,
	buildID string,
	platform string,
	pm *ProgressManager,
) (map[string]jobStatus, error) {
	// If the platform is not empty, we should check that the platform is actually present on the build
	// this is mostly to protect against users misspelling the platform
	if platform != "" {
		platformsForBuild, err := c.getPlatformsForModuleBuild(ctx, buildID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(platformsForBuild, platform) {
			return nil, fmt.Errorf("platform %q is not present on build %q", platform, buildID)
		}
	}

	statuses := make(map[string]jobStatus)
	ticker := time.NewTicker(moduleBuildPollingInterval)
	defer ticker.Stop()

	// Track the last build step to detect changes
	var lastBuildStep string
	var currentStepID string
	var buildStartCompleted bool

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			jobsResponse, err := c.listModuleBuildJobs(ctx, "", nil, &buildID)
			if err != nil {
				return nil, errors.Wrap(err, "failed to list module build jobs")
			}
			if len(jobsResponse.Jobs) == 0 {
				return nil, fmt.Errorf("build id %q returned no jobs", buildID)
			}
			// Loop through all the jobs and check if all the matching jobs are done
			allDone := true
			for _, job := range jobsResponse.Jobs {
				if platform == "" || job.Platform == platform {
					status := jobStatusFromProto(job.Status)
					statuses[job.Platform] = status

					// Handle progress spinner for build steps
					if pm != nil && job.GetBuildStep() != "" && job.GetBuildStep() != lastBuildStep {
						// On first build step, complete "build-start" with the build ID message
						if !buildStartCompleted {
							_ = pm.CompleteWithMessage("build-start", fmt.Sprintf("Build started (ID: %s)", buildID)) //nolint:errcheck
							buildStartCompleted = true
						}

						// Complete the previous step if it exists
						if currentStepID != "" {
							_ = pm.Complete(currentStepID) //nolint:errcheck
						}

						// Start a new step with IndentLevel = 1 (child of "Building...")
						currentStepID = "build-step-" + job.GetBuildStep()
						newStep := &Step{
							ID:          currentStepID,
							Message:     job.GetBuildStep(),
							Status:      StepPending,
							IndentLevel: 1,
						}
						pm.steps = append(pm.steps, newStep)
						pm.stepMap[currentStepID] = newStep

						_ = pm.Start(currentStepID) //nolint:errcheck
						lastBuildStep = job.GetBuildStep()
					}

					if status != jobStatusDone && status != jobStatusFailed {
						allDone = false
						break
					}
				}
			}
			// If all jobs are done, complete the last step and return
			if allDone {
				if pm != nil {
					// If build-start was never completed (no build steps received), complete it now
					if !buildStartCompleted {
						_ = pm.CompleteWithMessage("build-start", fmt.Sprintf("Build started (ID: %s)", buildID)) //nolint:errcheck
					}
					// Complete the last build step
					if currentStepID != "" {
						_ = pm.Complete(currentStepID) //nolint:errcheck
					}
				}
				return statuses, nil
			}
		}
	}
}

func (c *viamClient) getPlatformsForModuleBuild(ctx context.Context, buildID string) ([]string, error) {
	platforms := []string{}
	jobsResponse, err := c.listModuleBuildJobs(ctx, "", nil, &buildID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list module build jobs")
	}
	for _, job := range jobsResponse.Jobs {
		platforms = append(platforms, job.Platform)
	}
	return platforms, nil
}

func jobStatusFromProto(s buildpb.JobStatus) jobStatus {
	switch s {
	case buildpb.JobStatus_JOB_STATUS_IN_PROGRESS:
		return jobStatusInProgress
	case buildpb.JobStatus_JOB_STATUS_FAILED:
		return jobStatusFailed
	case buildpb.JobStatus_JOB_STATUS_DONE:
		return jobStatusDone
	case buildpb.JobStatus_JOB_STATUS_UNSPECIFIED:
		fallthrough
	default:
		return jobStatusUnspecified
	}
}

type reloadModuleArgs struct {
	PartID     string
	Module     string
	NoBuild    bool
	Local      bool
	NoProgress bool

	// CloudConfig is a path to the `viam.json`, or the config containing the robot ID.
	CloudConfig  string
	ModelName    string
	Workdir      string
	ResourceName string
	Path         string
	Annotation   string
	Builder      string
	// File is an optional path to a module tarball to upload (reload-local only).
	// When set, implies NoBuild and does not require build.path in meta.json.
	File string
}

// injectedFile is a file written into a source archive that is not read from disk.
type injectedFile struct {
	name    string
	content []byte
	// mode defaults to 0o644 when zero.
	mode int64
}

// readGitRevision returns a short identifier for the git revision checked out in repoPath
// (empty means the working directory), for example "a1b2c3d4", or "a1b2c3d4-dirty" when
// tracked files have uncommitted changes. It returns an empty string when the revision
// can't be read: the revision is informational, so a missing git binary or a directory
// that isn't a repo must not fail a reload.
func readGitRevision(ctx context.Context, repoPath string) string {
	if repoPath == "" {
		repoPath = "."
	}
	sha, err := gitOutput(ctx, repoPath, "rev-parse", "--short=8", "HEAD")
	if err != nil || sha == "" {
		return ""
	}
	// "dirty" follows `git describe --dirty`: only tracked files count, so build
	// artifacts left in the working directory don't mark every reload dirty. A status
	// we can't read only means we can't prove the tree is dirty.
	if status, err := gitOutput(ctx, repoPath, "status", "--porcelain", "--untracked-files=no"); err == nil && status != "" {
		return sha + "-dirty"
	}
	return sha
}

func gitOutput(ctx context.Context, repoPath string, args ...string) (string, error) {
	//nolint:gosec // the git subcommand is constant; only the repo path comes from the user
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (c *viamClient) createGitArchive(repoPath string) (string, error) {
	repoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", err
	}
	archivePath := filepath.Join(repoPath, ".VIAM_RELOAD_ARCHIVE.tar.gz")
	if err := c.writeSourceArchive(repoPath, archivePath, nil, nil); err != nil {
		return "", err
	}
	return archivePath, nil
}

// writeSourceArchive writes a tar.gz of the gitignore-filtered files under repoPath to archivePath.
// extraIgnores are gitignore patterns applied on top of the repo's own. Injected files are added
// after the walk and replace any file on disk at the same path.
func (c *viamClient) writeSourceArchive(
	repoPath, archivePath string, extraIgnores []string, injected []injectedFile,
) (err error) {
	// Remove existing archive if it exists
	if err := os.Remove(archivePath); err != nil && !os.IsNotExist(err) {
		return err
	}

	// Load gitignore patterns
	matcher, err := c.loadGitignorePatterns(repoPath, extraIgnores...)
	if err != nil {
		return errors.Wrap(err, "failed to load gitignore patterns")
	}

	// Create the tar.gz archive
	//nolint:gosec // archivePath is chosen by the caller, not user input
	archiveFile, err := os.Create(archivePath)
	if err != nil {
		return errors.Wrap(err, "failed to create archive file")
	}
	defer func() {
		if closeErr := archiveFile.Close(); closeErr != nil {
			err = multierr.Append(err, errors.Wrap(closeErr, "failed to close archive file"))
		}
	}()

	gzWriter := gzip.NewWriter(archiveFile)
	defer func() {
		if closeErr := gzWriter.Close(); closeErr != nil {
			err = multierr.Append(err, errors.Wrap(closeErr, "failed to close gzip writer"))
		}
	}()

	tarWriter := tar.NewWriter(gzWriter)
	defer func() {
		if closeErr := tarWriter.Close(); closeErr != nil {
			err = multierr.Append(err, errors.Wrap(closeErr, "failed to close tar writer"))
		}
	}()

	injectedPaths := make(map[string]bool, len(injected))
	for _, f := range injected {
		injectedPaths[f.name] = true
	}

	// Walk the filesystem and add files that are not ignored
	err = filepath.Walk(repoPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Skip the archive file itself
		if path == archivePath {
			return nil
		}

		// Get relative path from repo root
		relPath, err := filepath.Rel(repoPath, path)
		if err != nil {
			return err
		}
		if injectedPaths[filepath.ToSlash(relPath)] {
			return nil
		}

		// Skip directories and check if file should be ignored
		if info.IsDir() {
			// Skip .git directory
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			if c.shouldIgnore(relPath, matcher, true) {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip symlinks — filepath.Walk doesn't follow them, so they appear as
		// non-directory entries, but os.ReadFile would follow the link and fail
		// if the target is a directory (common in pnpm node_modules).
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		if c.shouldIgnore(relPath, matcher, false) {
			return nil
		}

		// Read file content
		//nolint:gosec // path is validated through filepath.Walk and relative path checks
		content, err := os.ReadFile(path)
		if err != nil {
			return errors.Wrapf(err, "failed to read file %s", relPath)
		}

		// Create tar header
		header := &tar.Header{
			Name:    filepath.ToSlash(relPath), // Use forward slashes in tar
			Mode:    int64(info.Mode()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}

		// Write header
		if err := tarWriter.WriteHeader(header); err != nil {
			return errors.Wrapf(err, "failed to write header for file %s", relPath)
		}

		// Write file content
		if _, err := tarWriter.Write(content); err != nil {
			return errors.Wrapf(err, "failed to write content for file %s", relPath)
		}

		return nil
	})
	if err != nil {
		return errors.Wrap(err, "failed to process filesystem files")
	}

	for _, f := range injected {
		mode := f.mode
		if mode == 0 {
			mode = 0o644
		}
		header := &tar.Header{Name: f.name, Mode: mode, Size: int64(len(f.content)), ModTime: time.Now()}
		if err := tarWriter.WriteHeader(header); err != nil {
			return errors.Wrapf(err, "failed to write header for file %s", f.name)
		}
		if _, err := tarWriter.Write(f.content); err != nil {
			return errors.Wrapf(err, "failed to write content for file %s", f.name)
		}
	}

	return nil
}

func (c *viamClient) loadGitignorePatterns(repoPath string, extraIgnores ...string) (gitignore.Matcher, error) {
	var patterns []gitignore.Pattern

	// Add default patterns to ignore common files
	defaultIgnores := []string{
		".git/",
		".DS_Store",
		"Thumbs.db",
		".VIAM_RELOAD_ARCHIVE.tar.gz", // Ignore the archive file itself
	}

	for _, pattern := range append(defaultIgnores, extraIgnores...) {
		patterns = append(patterns, gitignore.ParsePattern(pattern, nil))
	}

	// Recursively read .gitignore files from the repo tree. ReadPatterns walks
	// subdirectories, respects already-matched ignore rules (so it won't descend
	// into e.g. node_modules), and attaches the correct domain to each pattern so
	// that nested .gitignore rules are scoped to their directory.
	// If no .git directory exists, ReadPatterns still reads .gitignore files.
	fs := osfs.New(repoPath)
	repoPatterns, err := gitignore.ReadPatterns(fs, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to read gitignore patterns")
	}
	patterns = append(patterns, repoPatterns...)

	return gitignore.NewMatcher(patterns), nil
}

func (c *viamClient) shouldIgnore(relPath string, matcher gitignore.Matcher, isDir bool) bool {
	normalizedPath := filepath.ToSlash(relPath)
	return matcher.Match(strings.Split(normalizedPath, "/"), isDir)
}

//nolint:unused
func (c *viamClient) ensureModuleRegisteredInCloud(
	ctx context.Context, cmd *cli.Command, moduleID moduleID, pm *ProgressManager,
) error {
	_, err := c.getModule(ctx, moduleID)
	if err != nil {
		// Module is not registered in the cloud, prompt user for confirmation
		// Stop the spinner before prompting for user input to avoid interference
		// with the interactive prompt.
		if pm != nil {
			pm.Stop()
		}

		red := "\033[1;31m%s\033[0m"
		printf(cmd.Root().Writer, red, "Error: module not registered in cloud or you lack permissions to edit it.")

		yellow := "\033[1;33m%s\033[0m"
		printf(cmd.Root().Writer, yellow, "Info: The reloading process requires the module to first be registered in the cloud. "+
			"Do you want to proceed with module registration?")
		printf(cmd.Root().Writer, "Continue: y/n: ")
		if err := ctx.Err(); err != nil {
			return err
		}

		rawInput, err := bufio.NewReader(cmd.Root().Reader).ReadString('\n')
		if err != nil {
			return err
		}

		input := strings.ToUpper(strings.TrimSpace(rawInput))
		if input != "Y" {
			return errors.New("module reload aborted - module not registered in cloud")
		}

		// If user confirmed, we'll proceed with the reload which will register the module
		// The registration happens implicitly through the cloud build process
		// Restart the spinner after user input
		if pm != nil {
			if err := pm.Start("register"); err != nil {
				return err
			}
		}

		org, err := getOrgByModuleIDPrefix(ctx, c, moduleID.prefix)
		if err != nil {
			return err
		}
		// Create the module in the cloud
		_, err = c.createModule(ctx, moduleID.name, org.GetId())
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *viamClient) getOrgIDForPart(ctx context.Context, part *apppb.RobotPart) (string, error) {
	robot, err := c.client.GetRobot(ctx, &apppb.GetRobotRequest{
		Id: part.GetRobot(),
	})
	if err != nil {
		return "", err
	}

	location, err := c.client.GetLocation(ctx, &apppb.GetLocationRequest{
		LocationId: robot.Robot.GetLocation(),
	})
	if err != nil {
		return "", err
	}

	orgID := location.Location.PrimaryOrgIdentity.GetId()

	if orgID == "" {
		return "", errors.New("no primary org id found for location")
	}

	return orgID, nil
}

func (c *viamClient) triggerCloudReloadBuild(
	ctx context.Context,
	cmd *cli.Command,
	args reloadModuleArgs,
	manifest ModuleManifest,
	archivePath, partID string,
	reloadUnixTS int64,
	gitRev string,
) (string, error) {
	part, err := c.getRobotPart(ctx, partID)
	if err != nil {
		return "", err
	}
	if part.Part == nil {
		return "", fmt.Errorf("part with id=%s not found", partID)
	}
	if part.Part.UserSuppliedInfo == nil {
		return "", errors.New("unable to determine platform for part")
	}

	// use the primary org id for the machine as the reload module org
	orgID, err := c.getOrgIDForPart(ctx, part.Part)
	if err != nil {
		return "", err
	}

	moduleID, err := parseModuleID(manifest.ModuleID)
	if err != nil {
		return "", err
	}

	platform := part.Part.UserSuppliedInfo.Fields["platform"].GetStringValue()
	buildInfoReq := &buildpb.StartReloadBuildRequest{
		CloudBuild: &buildpb.StartReloadBuildRequest_BuildInfo{
			BuildInfo: &buildpb.ReloadBuildInfo{
				Platform: platform,
				Workdir:  &args.Workdir,
				ModuleId: manifest.ModuleID,
				Distro:   &manifest.Build.Distro,
			},
		},
	}
	if args.Builder != "" && args.Builder != builderDefault {
		buildInfoReq.Builder = &args.Builder
	}

	pkgInfoReq := &buildpb.StartReloadBuildRequest{
		CloudBuild: &buildpb.StartReloadBuildRequest_Package{
			Package: &v1.CreatePackageRequest{
				Package: &v1.CreatePackageRequest_Info{
					Info: &v1.PackageInfo{
						OrganizationId: orgID,
						Name:           moduleID.name,
						Version:        getReloadVersion(reloadSourceVersionPrefix, partID, reloadUnixTS, gitRev),
						Type:           v1.PackageType_PACKAGE_TYPE_MODULE,
					},
				},
			},
		},
	}

	stream, err := c.buildClient.StartReloadBuild(ctx)
	if err != nil {
		return "", err
	}
	resp, err := streamArchiveBuild(
		ctx,
		stream,
		archivePath,
		[]*buildpb.StartReloadBuildRequest{buildInfoReq, pkgInfoReq},
		getNextReloadBuildUploadRequest,
	)
	if err != nil {
		return "", err
	}
	if msg := resp.GetBuilderFallbackMessage(); msg != "" {
		printf(cmd.Root().ErrWriter, "Warning: %s", msg)
	}
	return resp.GetBuildId(), nil
}

func getNextReloadBuildUploadRequest(file *os.File) (*buildpb.StartReloadBuildRequest, int, error) {
	packagesRequest, byteLen, err := getNextPackageUploadRequest(file)
	if err != nil {
		return nil, 0, err
	}

	return &buildpb.StartReloadBuildRequest{
		CloudBuild: &buildpb.StartReloadBuildRequest_Package{
			Package: packagesRequest,
		},
	}, byteLen, nil
}

// moduleBuildStartFromSource packages the local source directory and starts a
// cloud build that publishes a new registry version of the module. This backs
// `viam module build start --from-source`.
func (c *viamClient) moduleBuildStartFromSource(
	ctx context.Context, cmd *cli.Command, args moduleBuildStartArgs,
) (string, error) {
	manifest, err := loadManifest(args.Module)
	if err != nil {
		return "", err
	}
	if manifest.Build == nil || manifest.Build.Build == "" {
		return "", errors.New(
			"your meta.json cannot have an empty build step. See 'viam module build --help' for more information",
		)
	}

	moduleID, err := parseModuleID(manifest.ModuleID)
	if err != nil {
		return "", err
	}
	org, err := getOrgByModuleIDPrefix(ctx, c, moduleID.prefix)
	if err != nil {
		return "", err
	}

	var platforms []string
	switch {
	case len(args.Platforms) > 0:
		platforms = args.Platforms
	case len(manifest.Build.Arch) > 0:
		platforms = manifest.Build.Arch
	default:
		platforms = defaultBuildInfo.Arch
	}

	// Cloud build cannot currently build Python modules for Windows targets.
	// Check the resolved target platforms — a Windows developer
	// is free to cloud-build a Python module for linux/darwin, and a macOS/Linux
	// developer requesting a windows/* target should be caught here regardless.
	if targetsWindowsPython(args.Module, platforms) {
		return "", errors.New("cloud build is not currently supported for Windows Python modules.\n" +
			"Build locally with 'viam module build local' and upload with 'viam module upload'")
	}

	// Clean the version argument to match github tag conventions, mirroring `module build start`.
	version := strings.TrimPrefix(args.Version, "v")

	sourcePath := args.Path
	if sourcePath == "" {
		sourcePath = "."
	}

	pm := newModuleBuildCloudProgressManager(args)
	defer pm.Stop()

	if err := pm.Start("prepare"); err != nil {
		return "", err
	}
	if err := pm.Start("archive"); err != nil {
		return "", err
	}
	archivePath, err := c.createGitArchive(sourcePath)
	if err != nil {
		_ = pm.FailWithMessage("archive", "Archive creation failed") //nolint:errcheck
		_ = pm.FailWithMessage("prepare", "Preparing for build...")  //nolint:errcheck
		return "", err
	}
	defer func() {
		if removeErr := os.Remove(archivePath); removeErr != nil && !os.IsNotExist(removeErr) {
			warningf(cmd.Root().ErrWriter, "failed to delete archive at %s", archivePath)
		}
	}()
	if err := pm.Complete("archive"); err != nil {
		return "", err
	}

	if err := pm.Start("upload-source"); err != nil {
		return "", err
	}
	buildID, err := c.uploadModuleSourceBuild(
		ctx, cmd, args, manifest, archivePath, org.GetId(), moduleID, version, platforms,
	)
	if err != nil {
		_ = pm.FailWithMessage("upload-source", "Upload failed")    //nolint:errcheck
		_ = pm.FailWithMessage("prepare", "Preparing for build...") //nolint:errcheck
		return "", err
	}
	if err := pm.Complete("upload-source"); err != nil {
		return buildID, err
	}
	if err := pm.Complete("prepare"); err != nil {
		return buildID, err
	}

	// Match `module build start`: buildID alone on stdout (for scripts/build-action),
	// follow-up instructions on stderr.
	printf(cmd.Root().ErrWriter, "Build started, follow the logs with:")
	printf(cmd.Root().ErrWriter, "	viam module build logs --id %s", buildID)
	printf(cmd.Root().Writer, buildID)

	if !args.Wait {
		return buildID, nil
	}

	if err := pm.Start("build"); err != nil {
		return buildID, err
	}
	if err := pm.Start("build-start"); err != nil {
		return buildID, err
	}
	statuses, err := c.waitForBuildToFinish(ctx, buildID, "", pm)
	if err != nil {
		_ = pm.FailWithMessage("build", "Building...") //nolint:errcheck
		return buildID, err
	}
	if buildErr := buildError(statuses); buildErr != nil {
		_ = pm.FailWithMessage("build", "Building...") //nolint:errcheck
		// Surface logs for any failed platform so the user can debug without a separate command.
		var logErrs error
		for platform, status := range statuses {
			if status != jobStatusFailed {
				continue
			}
			errorf(cmd.Root().ErrWriter, "Build %q failed on %s. Logs:", buildID, platform)
			if logErr := c.printModuleBuildLogs(ctx, buildID, platform); logErr != nil {
				logErrs = multierr.Append(logErrs, logErr)
			}
		}
		return buildID, multierr.Combine(buildErr, logErrs)
	}
	if err := pm.Complete("build"); err != nil {
		return buildID, err
	}
	infof(cmd.Root().ErrWriter, "Module version %s published successfully", version)
	return buildID, nil
}

// targetsWindowsPython returns true when the module appears to be a Python
// module (src/main.py exists next to meta.json) AND any of the requested target
// platforms is windows. The src/main.py marker matches the layout produced by
// `viam module generate` for Python modules.
func targetsWindowsPython(manifestPath string, platforms []string) bool {
	hasWindowsTarget := false
	for _, p := range platforms {
		if p == osWindows || strings.HasPrefix(p, osWindows+"/") {
			hasWindowsTarget = true
			break
		}
	}
	if !hasWindowsTarget {
		return false
	}
	mainPyPath := filepath.Join(filepath.Dir(manifestPath), "src", "main.py")
	_, err := os.Stat(mainPyPath)
	return err == nil
}

func newModuleBuildCloudProgressManager(args moduleBuildStartArgs) *ProgressManager {
	steps := []*Step{
		{ID: "prepare", Message: "Preparing for build...", CompletedMsg: "Prepared for build", IndentLevel: 0},
		{ID: "archive", Message: "Creating source code archive...", CompletedMsg: "Source code archive created", IndentLevel: 1},
		{ID: "upload-source", Message: "Uploading source code...", CompletedMsg: "Source code uploaded", IndentLevel: 1},
	}
	if args.Wait {
		steps = append(steps,
			&Step{ID: "build", Message: "Building...", CompletedMsg: "Built", IndentLevel: 0},
			&Step{ID: "build-start", Message: "Starting build...", IndentLevel: 1},
		)
	}
	return NewProgressManager(steps, WithProgressOutput(!args.NoProgress))
}

func (c *viamClient) uploadModuleSourceBuild(
	ctx context.Context,
	cmd *cli.Command,
	args moduleBuildStartArgs,
	manifest ModuleManifest,
	archivePath, orgID string,
	moduleID moduleID,
	version string,
	platforms []string,
) (string, error) {
	buildInfoReq := &buildpb.StartSourceUploadBuildRequest{
		CloudBuild: &buildpb.StartSourceUploadBuildRequest_BuildInfo{
			BuildInfo: &buildpb.SourceUploadBuildInfo{
				Platforms: platforms,
				Workdir:   &args.Workdir,
				ModuleId:  manifest.ModuleID,
				Distro:    &manifest.Build.Distro,
			},
		},
		ModuleVersion: version,
	}
	if args.Builder != "" && args.Builder != builderDefault {
		buildInfoReq.Builder = &args.Builder
	}

	pkgInfoReq := &buildpb.StartSourceUploadBuildRequest{
		CloudBuild: &buildpb.StartSourceUploadBuildRequest_Package{
			Package: &v1.CreatePackageRequest{
				Package: &v1.CreatePackageRequest_Info{
					Info: &v1.PackageInfo{
						OrganizationId: orgID,
						Name:           moduleID.name,
						Version:        version,
						Type:           v1.PackageType_PACKAGE_TYPE_MODULE,
					},
				},
			},
		},
	}

	stream, err := c.buildClient.StartSourceUploadBuild(ctx)
	if err != nil {
		return "", err
	}
	resp, err := streamArchiveBuild(
		ctx,
		stream,
		archivePath,
		[]*buildpb.StartSourceUploadBuildRequest{buildInfoReq, pkgInfoReq},
		getNextSourceUploadBuildRequest,
	)
	if err != nil {
		return "", err
	}
	if msg := resp.GetBuilderFallbackMessage(); msg != "" {
		printf(cmd.Root().ErrWriter, "Warning: %s", msg)
	}
	return resp.GetBuildId(), nil
}

func getNextSourceUploadBuildRequest(file *os.File) (*buildpb.StartSourceUploadBuildRequest, int, error) {
	packagesRequest, byteLen, err := getNextPackageUploadRequest(file)
	if err != nil {
		return nil, 0, err
	}
	return &buildpb.StartSourceUploadBuildRequest{
		CloudBuild: &buildpb.StartSourceUploadBuildRequest_Package{
			Package: packagesRequest,
		},
	}, byteLen, nil
}

// moduleCloudBuildInfo contains information needed to download a cloud build artifact.
type moduleCloudBuildInfo struct {
	ModuleID    string
	Version     string
	Platform    string
	ArchivePath string // Path to the temporary archive that should be deleted after download
	OrgID       string
}

// moduleCloudReload triggers a cloud build and returns info needed to download the artifact.
func (c *viamClient) moduleCloudReload(
	ctx context.Context,
	cmd *cli.Command,
	args reloadModuleArgs,
	platform string,
	manifest ModuleManifest,
	partID string,
	pm *ProgressManager,
	reloadUnixTS int64,
	gitRev string,
) (*moduleCloudBuildInfo, error) {
	// Start the "Preparing for build..." parent step (prints as header)
	if err := pm.Start("prepare"); err != nil {
		return nil, err
	}

	part, err := c.getRobotPart(ctx, partID)
	if err != nil {
		return nil, err
	}
	if part.Part == nil {
		return nil, fmt.Errorf("part with id=%s not found", partID)
	}
	orgID, err := c.getOrgIDForPart(ctx, part.Part)
	if err != nil {
		return nil, err
	}

	if err := pm.Start("archive"); err != nil {
		return nil, err
	}
	archivePath, err := c.createGitArchive(args.Path)
	if err != nil {
		_ = pm.FailWithMessage("archive", "Archive creation failed") //nolint:errcheck
		_ = pm.FailWithMessage("prepare", "Preparing for build...")  //nolint:errcheck
		return nil, err
	}
	if err := pm.Complete("archive"); err != nil {
		return nil, err
	}

	if err := pm.Start("upload-source"); err != nil {
		return nil, err
	}
	buildID, err := c.triggerCloudReloadBuild(ctx, cmd, args, manifest, archivePath, partID, reloadUnixTS, gitRev)
	if err != nil {
		_ = pm.FailWithMessage("upload-source", "Upload failed")    //nolint:errcheck
		_ = pm.FailWithMessage("prepare", "Preparing for build...") //nolint:errcheck
		return nil, err
	}
	if err := pm.Complete("upload-source"); err != nil {
		return nil, err
	}

	// Complete the "Preparing for build..." parent step AFTER all its children
	if err := pm.Complete("prepare"); err != nil {
		return nil, err
	}

	// Start the "Building..." parent step (prints as header)
	if err := pm.Start("build"); err != nil {
		return nil, err
	}

	// Start "Starting build..." and keep it active until first actual build step
	if err := pm.Start("build-start"); err != nil {
		return nil, err
	}

	// ensure the build completes before we try to download and use it
	// waitForBuildToFinish will complete "build-start" when first build step is received
	statuses, err := c.waitForBuildToFinish(ctx, buildID, platform, pm)
	if err != nil {
		_ = pm.FailWithMessage("build", "Building...") //nolint:errcheck
		return nil, err
	}

	// if the build failed, print the logs and return an error
	if statuses[platform] == jobStatusFailed {
		_ = pm.FailWithMessage("build", "Building...") //nolint:errcheck

		// Print error message without exiting (don't use Errorf since it calls os.Exit(1))
		errorf(c.c.Root().Writer, "Build %q failed to complete. Please check the logs below for more information.", buildID)

		if err = c.printModuleBuildLogs(ctx, buildID, platform); err != nil {
			return nil, err
		}

		return nil, errors.Errorf("Reloading module failed")
	}
	// Note: The "build" parent step will be completed by the caller after downloading artifacts

	// Return build info so the caller can download the artifact with a spinner
	return &moduleCloudBuildInfo{
		ModuleID:    manifest.ModuleID,
		OrgID:       orgID,
		Version:     getReloadVersion(reloadVersionPrefix, partID, reloadUnixTS, gitRev),
		Platform:    platform,
		ArchivePath: archivePath,
	}, nil
}

// IsReloadVersion checks if the version is a reload version.
func IsReloadVersion(version string) bool {
	return strings.HasPrefix(version, reloadVersionPrefix)
}

// ReloadModuleLocalAction builds a module locally, configures it on a robot, and starts or restarts it.
func ReloadModuleLocalAction(ctx context.Context, cmd *cli.Command, args reloadModuleArgs) error {
	return reloadModuleAction(ctx, cmd, args, false)
}

// ReloadModuleAction builds a module, configures it on a robot, and starts or restarts it.
func ReloadModuleAction(ctx context.Context, cmd *cli.Command, args reloadModuleArgs) error {
	return reloadModuleAction(ctx, cmd, args, true)
}

func reloadModuleAction(ctx context.Context, cmd *cli.Command, args reloadModuleArgs, cloudBuild bool) error {
	vc, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	// Create logger based on presence of debugFlag.
	logger := logging.FromZapCompatible(zap.NewNop().Sugar())
	globalArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	if globalArgs.Debug {
		logger = logging.NewDebugLogger("cli")
	}

	return reloadModuleActionInner(ctx, cmd, vc, args, logger, cloudBuild)
}

// getReloadVersion builds the pseudo-version used for reload packages. gitRev, when known,
// is appended so the version names the source revision the module was built from.
func getReloadVersion(versionPrefix, partID string, unixTS int64, gitRev string) string {
	version := fmt.Sprintf("%s-%s-%d", versionPrefix, partID, unixTS)
	if gitRev != "" {
		version += "-" + gitRev
	}
	return version
}

// reload with cloudbuild was supported starting in 0.90.0
// there are older versions of viam-servet that don't support ~/ file prefix, so lets avoid using them.
var reloadVersionSupported = semver.MustParse("0.90.0")

// reloadModuleActionInner is the testable inner reload logic.
func reloadModuleActionInner(
	ctx context.Context,
	cmd *cli.Command,
	vc *viamClient,
	args reloadModuleArgs,
	logger logging.Logger,
	cloudBuild bool,
) error {
	// TODO(RSDK-9727) it'd be nice for this to be a method on a viam client rather than taking one as an arg
	partID, err := resolvePartID(args.PartID, args.CloudConfig)
	if err != nil {
		return err
	}
	manifest, err := loadManifestOrNil(args.Module)
	if err != nil {
		return err
	}
	part, err := vc.getRobotPart(ctx, partID)
	if err != nil {
		return err
	}
	if part.Part == nil {
		return fmt.Errorf("part with id=%s not found", partID)
	}

	var partOs string
	var partArch string
	var platform string
	if part.Part.UserSuppliedInfo != nil {
		// Check if the viam-server version is supported for hot reloading
		if part.Part.UserSuppliedInfo.Fields["version"] != nil {
			// Note: developer instances of viam-server will not have a semver version (instead it is a git commit)
			// so we can safely ignore the error here, assuming that all real instances of viam-server will have a semver version
			version, err := semver.NewVersion(part.Part.UserSuppliedInfo.Fields["version"].GetStringValue())
			if err == nil && version.LessThan(reloadVersionSupported) {
				return fmt.Errorf("viam-server version %s is not supported for hot reloading,"+
					"please update to at least %s", version.Original(), reloadVersionSupported.Original())
			}
		}

		platform = part.Part.UserSuppliedInfo.Fields["platform"].GetStringValue()
		if partInfo := strings.SplitN(platform, "/", 2); len(partInfo) == 2 {
			partOs = partInfo[0]
			partArch = partInfo[1]
		}
	}

	// Create environment map with platform info
	environment := map[string]string{
		"VIAM_BUILD_OS":   partOs,
		"VIAM_BUILD_ARCH": partArch,
	}

	// Add all environment variables with VIAM_ prefix
	for _, envVar := range os.Environ() {
		if parts := strings.SplitN(envVar, "=", 2); len(parts) == 2 && strings.HasPrefix(parts[0], "VIAM_") {
			environment[parts[0]] = parts[1]
		}
	}
	// Compute reload time once, used for both the package version and config reload_time
	reloadTime := time.Now().UTC()

	// Python modules can opt in to uploading their source as the reload package instead of
	// building, locally or in the cloud. Asked before progress output starts so the prompt renders.
	sourceReload := false
	if !args.Local && args.File == "" && !args.NoBuild {
		switch {
		case partOs == osWindows:
			if reloadsFromSource(manifest) {
				warningf(cmd.Root().ErrWriter, "reload_from_source is not supported on Windows machines; building instead")
			}
		case reloadsFromSource(manifest):
			sourceReload = true
		case looksLikePythonTemplateModule(args.Module, manifest) && manifest.Build.ReloadFromSource == nil:
			if sourceReload, err = offerReloadFromSource(cmd, args.Module, manifest); err != nil {
				return err
			}
		}
	}
	if sourceReload {
		cloudBuild = false
	}
	// The machine downloads the reload package from the registry rather than receiving it over
	// the shell service.
	cloudReload := cloudBuild || sourceReload

	// The git revision of the source being reloaded, stamped onto the reload version so the
	// running module can be traced back to a commit. Empty when the source isn't in a git repo.
	gitRev := readGitRevision(ctx, args.Path)

	// note: configureModule and restartModule signal the robot via different channels.
	// Running this command in rapid succession can cause an extra restart because the
	// CLI will see configuration changes before the robot, and skip to the needsRestart
	// case on the second call. Because these are triggered by user actions, we're okay
	// with this behavior, and the robot will eventually converge to what is in config.

	// Define all steps upfront (build + reload) with clear parent/child relationships.
	// Cloud builds skip download/shell/upload since the machine downloads directly from cloud.
	var allSteps []*Step
	switch {
	case sourceReload:
		allSteps = []*Step{
			{ID: "reload", Message: "Reloading to part...", CompletedMsg: "Reloaded to part", IndentLevel: 0},
			{ID: "archive", Message: "Creating source code archive...", CompletedMsg: "Source code archive created", IndentLevel: 1},
			{ID: "upload", Message: "Uploading source package...", CompletedMsg: "Source package uploaded", IndentLevel: 1},
			{ID: "configure", Message: "Configuring module...", CompletedMsg: "Module configured", IndentLevel: 1},
			{ID: "wait", Message: "Waiting for machine to apply reload...", CompletedMsg: "Machine applied reload", IndentLevel: 1},
			{ID: "resource", Message: "Adding resource...", CompletedMsg: "Resource added", IndentLevel: 1},
		}
	case cloudBuild:
		allSteps = []*Step{
			{ID: "prepare", Message: "Preparing for build...", CompletedMsg: "Prepared for build", IndentLevel: 0},
			{ID: "archive", Message: "Creating source code archive...", CompletedMsg: "Source code archive created", IndentLevel: 1},
			{ID: "upload-source", Message: "Uploading source code...", CompletedMsg: "Source code uploaded", IndentLevel: 1},
			{ID: "build", Message: "Building...", CompletedMsg: "Built", IndentLevel: 0},
			{ID: "build-start", Message: "Starting build...", IndentLevel: 1},
			// Dynamic build steps (e.g., "Spin up environment", "Install dependencies") are added at runtime with IndentLevel: 1
			{ID: "reload", Message: "Reloading to part...", CompletedMsg: "Reloaded to part", IndentLevel: 0},
			{ID: "configure", Message: "Configuring module...", CompletedMsg: "Module configured", IndentLevel: 1},
			{ID: "wait", Message: "Waiting for machine to apply reload...", CompletedMsg: "Machine applied reload", IndentLevel: 1},
			{ID: "resource", Message: "Adding resource...", CompletedMsg: "Resource added", IndentLevel: 1},
		}
	default:
		allSteps = []*Step{
			{ID: "prepare", Message: "Preparing for build...", CompletedMsg: "Prepared for build", IndentLevel: 0},
			{ID: "register", Message: "Ensuring module is registered...", CompletedMsg: "Module is registered", IndentLevel: 1},
			{ID: "archive", Message: "Creating source code archive...", CompletedMsg: "Source code archive created", IndentLevel: 1},
			{ID: "upload-source", Message: "Uploading source code...", CompletedMsg: "Source code uploaded", IndentLevel: 1},
			{ID: "build", Message: "Building...", CompletedMsg: "Built", IndentLevel: 0},
			{ID: "build-start", Message: "Starting build...", IndentLevel: 1},
			// Dynamic build steps (e.g., "Spin up environment", "Install dependencies") are added at runtime with IndentLevel: 1
			{ID: "reload", Message: "Reloading to part...", CompletedMsg: "Reloaded to part", IndentLevel: 0},
			{ID: "download", Message: "Downloading build artifact...", CompletedMsg: "Build artifact downloaded", IndentLevel: 1},
			{ID: "shell", Message: "Setting up shell service...", CompletedMsg: "Shell service ready", IndentLevel: 1},
			{ID: "upload", Message: "Uploading package...", CompletedMsg: "Package uploaded", IndentLevel: 1},
			{ID: "configure", Message: "Configuring module...", CompletedMsg: "Module configured", IndentLevel: 1},
			{ID: "restart", Message: "Restarting module...", CompletedMsg: "Module restarted successfully", IndentLevel: 1},
			{ID: "wait", Message: "Waiting for machine to apply reload...", CompletedMsg: "Machine applied reload", IndentLevel: 1},
			{ID: "resource", Message: "Adding resource...", CompletedMsg: "Resource added", IndentLevel: 1},
		}
	}

	pm := NewProgressManager(allSteps, WithProgressOutput(!args.NoProgress))
	defer pm.Stop()

	if len(args.PartID) == 0 && !args.NoProgress {
		printf(cmd.Root().ErrWriter, "Reloading to the machine configured at %s", args.CloudConfig)
	}

	if gitRev != "" {
		infof(cmd.Root().ErrWriter, "reloading git revision %s", gitRev)
	}

	if args.File != "" {
		args.NoBuild = true
	}

	var needsRestart bool
	var buildPath string
	var buildInfo *moduleCloudBuildInfo
	switch {
	case args.File != "":
		// --file provides the tarball to upload; skip building and do not require build.path.
		if cloudBuild {
			return errors.New("--file is only supported with 'reload-local'")
		}
		if args.Local {
			return errors.New("--file cannot be used with --local (nothing to upload)")
		}
		if manifest == nil {
			return fmt.Errorf(`manifest not found at "%s". manifest required for reload`, args.Module)
		}
		buildPath = args.File
		if manifest.Build == nil {
			manifest.Build = &manifestBuildInfo{}
		}
		// Destination and reload_path on the robot use this basename; the upload
		// source remains the full path in buildPath.
		manifest.Build.Path = filepath.Base(args.File)
	case sourceReload:
		if err := pm.Start("reload"); err != nil {
			return err
		}
		if err := pm.Start("archive"); err != nil {
			return err
		}
		archivePath, tmpDir, err := vc.packagePythonSourceReload(args.Module)
		if err != nil {
			_ = pm.Fail("archive", err)                              //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		defer goutils.UncheckedErrorFunc(func() error { return os.RemoveAll(tmpDir) })
		if err := pm.Complete("archive"); err != nil {
			return err
		}
		if err := pm.Start("upload"); err != nil {
			return err
		}
		// The package version and the config's reload_time both come from reloadTime, which is how
		// the app resolves the package this machine downloads.
		if err := vc.uploadPythonSourceReload(ctx, part.Part, partID, manifest, platform, archivePath, reloadTime.Unix()); err != nil {
			_ = pm.Fail("upload", err)                               //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		if err := pm.Complete("upload"); err != nil {
			return err
		}
	case !args.NoBuild:
		if manifest == nil {
			return fmt.Errorf(`manifest not found at "%s". manifest required for build`, args.Module)
		}
		if manifest.Build == nil || manifest.Build.Build == "" {
			return errors.New("your meta.json cannot have an empty build step. It is required for 'reload' and 'reload-local' commands")
		}
		if !cloudBuild {
			err = moduleBuildLocalAction(ctx, cmd, manifest, environment)
			buildPath = manifest.Build.Path
		} else {
			buildInfo, err = vc.moduleCloudReload(ctx, cmd, args, platform, *manifest, partID, pm, reloadTime.Unix(), gitRev)
			if err != nil {
				return err
			}

			// Complete the build phase before starting reload
			if err := pm.Complete("build"); err != nil {
				return err
			}

			// For cloud builds, the machine downloads the package directly from the cloud.
			// No need to download the artifact or copy it via shell service.

			// Delete the archive we created
			if err := os.Remove(buildInfo.ArchivePath); err != nil {
				warningf(cmd.Root().Writer, "failed to delete archive at %s", buildInfo.ArchivePath)
			}
		}
		if err != nil {
			return err
		}
	default:
		// --no-build flag is set, look for existing artifact (only for reload-local)
		if manifest == nil || manifest.Build == nil {
			return fmt.Errorf(`manifest not found at "%s". manifest required for reload`, args.Module)
		}
		buildPath = manifest.Build.Path
	}

	// destination for the module archive on the machine; empty for cloud builds
	// and local reloads, which don't shell-copy an archive over.
	var dest string

	// machine is the connection opened for the shell copy, reused by the restart and reload wait.
	var machine *client.RobotClient
	closeMachine := func() {
		if machine != nil {
			goutils.UncheckedError(machine.Close(ctx))
			machine = nil
		}
	}
	defer closeMachine()

	// For cloud reloads, the machine downloads the package directly from the cloud.
	// Skip the shell copy and go straight to configure.
	switch {
	case sourceReload:
		// "reload" was started before the source upload.
	case cloudBuild:
		if err := pm.Start("reload"); err != nil {
			return err
		}
	case !args.Local:
		if manifest == nil || manifest.Build == nil || buildPath == "" {
			return errors.New(
				"remote reloading requires a meta.json with the 'build.path' field set. " +
					"try --local if you are testing on the same machine, or pass --file with a tarball.",
			)
		}
		if err := validateReloadableArchive(cmd, buildPath, manifest.FirstRun); err != nil {
			return err
		}

		if err := pm.Start("reload"); err != nil {
			return err
		}
		if err := pm.Start("shell"); err != nil {
			return err
		}
		shellAdded, err := addShellService(ctx, cmd, vc, logger, part.Part, true)
		if err != nil {
			_ = pm.Fail("shell", err)                                //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		if shellAdded {
			if err := pm.CompleteWithMessage("shell", "Shell service installed"); err != nil {
				return err
			}
		} else {
			if err := pm.CompleteWithMessage("shell", "Shell service already exists"); err != nil {
				return err
			}
		}

		globalArgs, err := getGlobalArgs(cmd)
		if err != nil {
			return err
		}
		// Dial once and keep the connection for the VIAM_HOME query, the copy, the restart, and
		// the reload wait, since each WebRTC dial costs a couple of seconds.
		shellSvc, robotClient, dialErr := vc.connectToShellServiceFqdn(ctx, part.Part.Fqdn, globalArgs.Debug, logger)
		if dialErr == nil {
			machine = robotClient
		}
		dest = reloadingDestination(manifest, vc.machineViamHome(ctx, cmd, shellSvc))

		if err := pm.Start("upload"); err != nil {
			return err
		}
		copyFunc := func() error {
			if machine == nil {
				svc, robotClient, err := vc.connectToShellServiceFqdn(ctx, part.Part.Fqdn, globalArgs.Debug, logger)
				if err != nil {
					return err
				}
				shellSvc, machine = svc, robotClient
			}
			err := vc.copyFilesToMachineInner(
				ctx,
				shellSvc,
				machine,
				false, // allowRecursion
				false, // preserve
				[]string{buildPath},
				dest,
				true, // noProgress
				logger,
			)
			if err != nil {
				// A retry usually follows a connection-level failure, so it dials fresh.
				closeMachine()
			}
			return err
		}
		attemptCount, err := vc.retryableCopy(
			cmd,
			pm,
			copyFunc,
			false,
		)
		if err != nil {
			_ = pm.Fail("upload", err)                               //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			// A logout during refresh is unrecoverable; surface it rather than suggesting a retry.
			if errors.Is(err, errLoggedOut) {
				return err
			}
			return fmt.Errorf("all %d copy attempts failed. You can retry the copy later, "+
				"skipping the build step with: viam module reload --no-build --part-id %s", attemptCount, partID)
		}
		if err := pm.Complete("upload"); err != nil {
			return err
		}
	default:
		// For local builds, start the "Reloading to part..." parent step right before configure
		if err := pm.Start("reload"); err != nil {
			return err
		}
	}

	if err := pm.Start("configure"); err != nil {
		return err
	}
	var newPart *apppb.RobotPart
	newPart, needsRestart, err = configureModule(
		ctx, cmd, vc, manifest, part.Part, args.Local, cloudReload, reloadUser(vc.conf), args.Annotation, reloadTime.Unix(), dest,
	)
	// if the module has been configured, the cached response we have may no longer accurately reflect
	// the update, so we set the updated `part.Part`
	if newPart != nil {
		part.Part = newPart
	}

	if err != nil {
		_ = pm.Fail("configure", err)                            //nolint:errcheck
		_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
		return err
	}

	if !needsRestart {
		if err := pm.CompleteWithMessage("configure", "Module added to part"); err != nil {
			return err
		}
	} else {
		if err := pm.CompleteWithMessage("configure", "Module already exists on part"); err != nil {
			return err
		}
	}

	if needsRestart {
		if err := pm.Start("restart"); err != nil {
			return err
		}
		// Restart the module configureModule just wrote. Its config name is derived from the
		// module ID, so the request uses that ID rather than a --name/--id selector.
		restartReq, err := reloadRestartRequest(manifest)
		if err != nil {
			_ = pm.Fail("restart", err)                              //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		if err = restartModule(ctx, cmd, vc, part.Part, restartReq, machine, logger); err != nil {
			_ = pm.Fail("restart", err)                              //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		if err := pm.Complete("restart"); err != nil {
			return err
		}
	}

	if manifest != nil {
		if err := pm.Start("wait"); err != nil {
			return err
		}
		moduleName := configuredModuleName(part.Part, manifest.ModuleID)
		modStatus, err := vc.waitForModuleReload(ctx, cmd, part.Part, moduleName, reloadTime, needsRestart, machine, logger)
		if err != nil {
			_ = pm.Fail("wait", err)                                 //nolint:errcheck
			_ = pm.FailWithMessage("reload", "Reloading to part...") //nolint:errcheck
			return err
		}
		waitMessage := "Machine applied reload"
		switch {
		case errors.Is(modStatus.Error, errReloadWithoutModuleStatus):
			waitMessage = reloadWithoutModuleStatusMessage
		case modStatus.State == modulestatus.ModuleStateUnhealthy:
			waitMessage = "Machine applied reload (module unhealthy)"
			if modStatus.Error != nil {
				warningf(cmd.Root().ErrWriter, "module %q reloaded but is unhealthy: %v", moduleName, modStatus.Error)
			} else {
				warningf(cmd.Root().ErrWriter, "module %q reloaded but is unhealthy", moduleName)
			}
		}
		if err := pm.CompleteWithMessage("wait", waitMessage); err != nil {
			return err
		}
	}

	if args.ModelName != "" {
		if err := vc.redialApp(ctx); err != nil {
			return err
		}
		if err := pm.Start("resource"); err != nil {
			return err
		}
		if err = vc.addResourceFromModule(cmd, part.Part, manifest, args.ModelName, args.ResourceName); err != nil {
			_ = pm.FailWithMessage("resource", fmt.Sprintf("Failed to add resource: %v", err)) //nolint:errcheck
			warningf(cmd.Root().ErrWriter, "unable to add requested resource to robot config: %s", err)
		} else {
			resourceName := args.ResourceName
			if resourceName == "" {
				resourceName = args.ModelName
			}
			if err := pm.CompleteWithMessage("resource", fmt.Sprintf("Added %s", resourceName)); err != nil {
				return err
			}
		}
	}

	// Complete the parent "Reloading to part..." step
	if err := pm.Complete("reload"); err != nil {
		return err
	}

	return nil
}

// this chooses a destination path for the module archive under the machine's
// VIAM_HOME (see machineViamHome). Uses path (not filepath) so a Windows CLI
// never sends backslashes to the machine.
func reloadingDestination(manifest *ModuleManifest, viamHome string) string {
	return path.Join(viamHome,
		config.PackagesDirName+config.LocalPackagesSuffix,
		utils.SanitizePath(localizeModuleID(manifest.ModuleID)+"-"+manifest.Build.Path))
}

// validateReloadableArchive returns an error if there is a fatal issue (for now just file not found).
// It also logs warnings for likely problems, such as a missing meta.json or a first_run script
// declared in the manifest but absent from the archive.
func validateReloadableArchive(cmd *cli.Command, archivePath, firstRun string) (err error) {
	//nolint:gosec // archivePath is a user-provided path from meta.json build.path or --file
	reader, err := os.Open(archivePath)
	if err != nil {
		return errors.Wrap(err, "error opening module archive")
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			err = multierr.Append(err, errors.Wrap(closeErr, "failed to close module archive"))
		}
	}()
	decompressed, err := gzip.NewReader(reader)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := decompressed.Close(); closeErr != nil {
			err = multierr.Append(err, errors.Wrap(closeErr, "failed to close gzip reader"))
		}
	}()
	archive := tar.NewReader(decompressed)
	metaFound := false
	firstRunFound := false
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.Wrapf(err, "reading tar at %s", archivePath)
		}
		name := filepath.Base(header.Name)
		if name == "meta.json" {
			metaFound = true
		}
		if firstRun != "" && name == filepath.Base(firstRun) {
			firstRunFound = true
		}
		if metaFound && (firstRun == "" || firstRunFound) {
			break
		}
	}
	if !metaFound {
		warningf(cmd.Root().ErrWriter, "archive at %s doesn't contain a meta.json, your module will probably fail to start", archivePath)
	}
	if firstRun != "" && !firstRunFound {
		warningf(cmd.Root().ErrWriter,
			"archive at %s doesn't contain the first_run script %q declared in meta.json; "+
				"the script will not run on the target machine. Include it in your build artifact",
			archivePath, firstRun)
	}
	return nil
}

// resolvePartID takes an optional provided part ID (from partFlag), and an optional default viam.json, and returns a part ID to use.
func resolvePartID(partIDFromFlag, cloudJSON string) (string, error) {
	if len(partIDFromFlag) > 0 {
		return partIDFromFlag, nil
	}
	if len(cloudJSON) == 0 {
		return "", errors.New("no --part and no default json")
	}
	conf, err := config.ReadLocalConfig(cloudJSON, logging.NewLogger("config"))
	if err != nil {
		return "", fmt.Errorf("did not receive part ID and no cloud config found at %s. "+
			"Provide --part-id or run this on a machine where viam-server has stored its cloud config", cloudJSON)
	}
	if conf.Cloud == nil {
		return "", fmt.Errorf("unknown failure opening viam.json at: %s", cloudJSON)
	}
	return conf.Cloud.ID, nil
}

type resolveTargetModuleArgs struct {
	Name string
	ID   string
}

// resolveTargetModule looks at name / id flags and packs a RestartModuleRequest.
// Used by `viam module restart`, where --name and --id choose the module.
// Reload does not use this. It always restarts the module ID from meta.json, because
// viam-server matches --name against the config module name, which is derived from that ID.
func resolveTargetModule(cmd *cli.Command, manifest *ModuleManifest) (*robot.RestartModuleRequest, error) {
	args := parseStructFromCtx[resolveTargetModuleArgs](cmd)
	modName := args.Name
	modID := args.ID
	// todo: use MutuallyExclusiveFlags for this when urfave/cli 3.x is stable
	if (len(modName) > 0) && (len(modID) > 0) {
		return nil, fmt.Errorf("provide at most one of --%s and --%s", generalFlagName, generalFlagID)
	}
	request := &robot.RestartModuleRequest{}

	if len(modName) > 0 {
		request.ModuleName = modName
	} else if len(modID) > 0 {
		request.ModuleID = modID
	} else if manifest != nil {
		request.ModuleID = manifest.ModuleID
	} else {
		return nil, fmt.Errorf("if there is no meta.json, provide one of --%s or --%s", generalFlagName, generalFlagID)
	}
	return request, nil
}

// reloadRestartRequest identifies the module to restart after a reload.
// Reload requires meta.json, and the config edit finds the module by its module ID,
// so the restart uses that same ID.
func reloadRestartRequest(manifest *ModuleManifest) (*robot.RestartModuleRequest, error) {
	if manifest == nil {
		return nil, errors.New("reload requires a meta.json to identify the module to restart")
	}
	return &robot.RestartModuleRequest{ModuleID: manifest.ModuleID}, nil
}

type moduleRestartArgs struct {
	PartID      string
	Module      string
	CloudConfig string
}

// ModuleRestartAction triggers a restart of the requested module.
func ModuleRestartAction(ctx context.Context, cmd *cli.Command, args moduleRestartArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	partID, err := resolvePartID(args.PartID, args.CloudConfig)
	if err != nil {
		return err
	}

	part, err := client.getRobotPart(ctx, partID)
	if err != nil {
		return err
	}

	manifest, err := loadManifestOrNil(args.Module)
	if err != nil {
		return err
	}
	logger := logging.FromZapCompatible(zap.NewNop().Sugar())

	restartReq, err := resolveTargetModule(cmd, manifest)
	if err != nil {
		return err
	}
	return restartModule(ctx, cmd, client, part.Part, restartReq, nil, logger)
}

// restartModule restarts a module on a robot. It uses machine if non-nil, falling back to a
// connection authenticated with the machine's API key if machine rejects the caller's credentials.
func restartModule(
	ctx context.Context,
	cmd *cli.Command,
	vc *viamClient,
	part *apppb.RobotPart,
	restartReq *robot.RestartModuleRequest,
	machine *client.RobotClient,
	logger logging.Logger,
) error {
	// TODO(RSDK-9727) it'd be nice for this to be a method on a viam client rather than taking one as an arg
	args, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	if machine != nil {
		debugf(cmd.Root().Writer, args.Debug, "restarting module %v", restartReq)
		err := machine.RestartModule(ctx, *restartReq)
		if code := status.Code(err); code != codes.PermissionDenied && code != codes.Unauthenticated {
			return err
		}
		debugf(cmd.Root().Writer, args.Debug, "restart rejected (%v); retrying with the machine API key", err)
	}
	if err := vc.redialApp(ctx); err != nil {
		return err
	}
	apiRes, err := vc.client.GetRobotAPIKeys(ctx, &apppb.GetRobotAPIKeysRequest{RobotId: part.Robot})
	if err != nil {
		return err
	}
	if len(apiRes.ApiKeys) == 0 {
		return errors.New("API keys list for this machine is empty. You can create one with \"viam machine api-key create\"")
	}
	key := apiRes.ApiKeys[0]
	debugf(cmd.Root().Writer, args.Debug, "using API key: %s %s", key.ApiKey.Id, key.ApiKey.Name)
	creds := rpc.WithEntityCredentials(key.ApiKey.Id, rpc.Credentials{
		Type:    rpc.CredentialsTypeAPIKey,
		Payload: key.ApiKey.Key,
	})
	robotClient, err := client.New(ctx, part.Fqdn, logger,
		client.WithDialOptions(creds),
		client.WithoutRPCSubtypes(),
	)
	if err != nil {
		return err
	}
	defer robotClient.Close(ctx) //nolint: errcheck
	debugf(cmd.Root().Writer, args.Debug, "restarting module %v", restartReq)
	// todo: make this a stream so '--wait' can tell user what's happening
	return robotClient.RestartModule(ctx, *restartReq)
}
