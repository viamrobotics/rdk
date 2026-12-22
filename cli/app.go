package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/urfave/cli/v3"

	"go.viam.com/rdk/logging"
)

// CLI flags.
const (
	flagAll = "all"

	baseURLFlag                 = "base-url"
	configFlag                  = "config"
	debugFlag                   = "debug"
	profileFlag                 = "profile"
	disableProfilesFlag         = "disable-profiles"
	profileFlagName             = "profile-name"
	checkConnectionIntervalFlag = "check-connection-interval"

	// TODO: RSDK-6683.
	quietFlag = "quiet"

	logsFlagOutputFile = "output"
	logsFlagKeyword    = "keyword"
	logsFlagLevels     = "levels"
	logsFlagErrors     = "errors"
	logsFlagTail       = "tail"
	logsFlagRange      = "range"
	logsFlagOrder      = "order"

	runFlagData      = "data"
	runFlagStream    = "stream"
	runFlagComponent = "component"

	loginFlagDisableBrowser = "disable-browser-open"
	loginFlagKey            = "key"

	// Flags shared by logs, api-key, module, ml-training, package, and data subcommands.
	generalFlagOrganization      = "organization"
	generalFlagAliasOrg          = "org"
	generalFlagAliasOrgName      = "org-name"
	generalFlagOrgID             = "org-id"
	generalFlagLocation          = "location"
	generalFlagNewLocation       = "new-location"
	generalFlagAliasLocationName = "location-name"
	generalFlagLocationID        = "location-id"
	generalFlagMachine           = "machine"
	generalFlagMachineName       = "machine-name"
	generalFlagMachineID         = "machine-id"
	generalFlagAliasRobot        = "robot"
	generalFlagAliasRobotID      = "robot-id"
	generalFlagPart              = "part"
	generalFlagPartName          = "part-name"
	generalFlagPartID            = "part-id"
	generalFlagFragment          = "fragment"
	generalFlagID                = "id"
	generalFlagKeyID             = "key-id"
	generalFlagName              = "name"
	generalFlagNewName           = "new-name"
	generalFlagModelName         = "model-name"
	generalFlagMethod            = "method"
	generalFlagDestination       = "destination"
	generalFlagVersion           = "version"
	generalFlagAt                = "at"
	generalFlagCount             = "count"
	generalFlagPath              = "path"
	generalFlagType              = "type"
	generalFlagResourceSubtype   = "resource-subtype"
	generalFlagTags              = "tags"
	generalFlagStart             = "start"
	generalFlagEnd               = "end"
	generalFlagNoProgress        = "no-progress"
	generalFlagAPI               = "api"
	generalFlagArgs              = "args"
	generalFlagDryRun            = "dry-run"
	generalFlagConfig            = "config"
	generalFlagResourceName      = "resource-name"
	generalFlagAliasResource     = "resource"
	generalFlagAddress           = "address"
	generalFlagLatest            = "latest"
	generalFlagFormat            = "format"

	moduleFlagLanguage        = "language"
	moduleFlagPublicNamespace = "public-namespace"
	moduleFlagPath            = "module"
	moduleFlagPlatform        = "platform"
	moduleFlagForce           = "force"
	moduleFlagBinary          = "binary"
	moduleFlagLocal           = "local"
	moduleFlagHomeDir         = "home"
	moduleCreateLocalOnly     = "local-only"
	moduleFlagVisibility      = "visibility"
	moduleFlagResourceType    = "resource-type"
	moduleFlagRegister        = "register"
	moduleFlagGenerateType    = "generate-type"
	moduleFlagAppName         = "app-name"
	moduleFlagAppType         = "app-type"
	moduleFlagUpload          = "upload"
	moduleFlagAnnotation      = "annotation"
	moduleFlagFile            = "file"

	moduleBuildFlagRef         = "ref"
	moduleBuildFlagWait        = "wait"
	moduleBuildFlagFromSource  = "from-source"
	moduleBuildFlagToken       = "token"
	moduleBuildFlagWorkdir     = "workdir"
	moduleBuildFlagPlatforms   = "platforms"
	moduleBuildFlagBuilder     = "builder"
	moduleBuildFlagGroupLogs   = "group-logs"
	moduleBuildRestartOnly     = "restart-only"
	moduleBuildFlagNoBuild     = "no-build"
	moduleBuildFlagCloudConfig = "cloud-config"
	moduleBuildFlagID          = "build-id"
	moduleBuildFlagOAuthLink   = "oauth-link"
	moduleBuildFlagRepo        = "repo"

	mlTrainingFlagName           = "script-name"
	mlTrainingFlagFramework      = "framework"
	mlTrainingFlagModuleResource = "module-resource"
	mlTrainingFlagDraft          = "draft"
	mlTrainingFlagVisibility     = "visibility"
	mlTrainingFlagDescription    = "description"
	mlTrainingFlagURL            = "url"
	mlTrainingFlagIncludeURIs    = "include-uris"
	mlTrainingFlagContainerID    = "container-id"
	mlRegisterContainersImageURI = "uri"

	dataFlagDataType                       = "data-type"
	dataFlagOrgIDs                         = "org-ids"
	dataFlagLocationIDs                    = "location-ids"
	dataFlagAliasRobotName                 = "robot-name"
	dataFlagComponentType                  = "component-type"
	dataFlagComponentName                  = "component-name"
	dataFlagMimeTypes                      = "mime-types"
	dataFlagParallelDownloads              = "parallel"
	dataFlagBboxLabels                     = "bbox-labels"
	dataFlagDeleteTabularDataOlderThanDays = "delete-older-than-days"
	dataFlagDatabasePassword               = "password"
	dataFlagFilterTags                     = "filter-tags"
	dataFlagTimeout                        = "timeout"
	dataFlagCollectionType                 = "collection-type"
	dataFlagPipelineName                   = "pipeline-name"
	dataFlagPipelineID                     = "pipeline-id"
	dataFlagSQL                            = "sql"
	dataFlagMQL                            = "mql"
	dataFlagMQLFile                        = "mql-path"
	dataFlagDataSourceType                 = "data-source-type"
	dataFlagIndexName                      = "index-name"
	dataFlagIndexSpecFile                  = "index-path"
	dataFlagLimit                          = "limit"

	datapipelineFlagSchedule       = "schedule"
	datapipelineFlagEnableBackfill = "enable-backfill"

	packageFlagFramework = "model-framework"
	packageFlagModelType = "model-type"

	oauthAppFlagClientID             = "client-id"
	oauthAppFlagClientName           = "client-name"
	oauthAppFlagClientAuthentication = "client-authentication"
	oauthAppFlagPKCE                 = "pkce"
	oauthAppFlagEnabledGrants        = "enabled-grants"
	oauthAppFlagURLValidation        = "url-validation"
	oauthAppFlagOriginURIs           = "origin-uris"
	oauthAppFlagRedirectURIs         = "redirect-uris"
	oauthAppFlagInviteRedirectURI    = "invite-redirect-uri"
	oauthAppFlagLogoutURI            = "logout-uri"
	unspecified                      = "unspecified"

	cpFlagRecursive = "recursive"
	cpFlagPreserve  = "preserve"

	tunnelFlagLocalPort       = "local-port"
	tunnelFlagDestinationPort = "destination-port"

	organizationFlagSupportEmail = "support-email"
	organizationFlagLogoPath     = "logo-path"

	xacroFlagInputFile         = "input-file"
	xacroFlagOutputFile        = "output-file"
	xacroFlagDockerImg         = "docker-image"
	xacroFlagPackageXML        = "package-xml"
	xacroFlagCollapseFixedJnts = "collapse-fixed-joints"
	xacroFlagInstallPackages   = "install-packages"
	xacroFlagROSDistro         = "ros-distro"

	kinematicsFlagInputFile   = "input-file"
	kinematicsFlagOutputFile  = "output-file"
	kinematicsFlagPackageRoot = "package-root"
	kinematicsFlagOutputFrame = "output-frame"
	kinematicsFlagDecimate    = "decimate"

	// Printing every revision of a frequently-edited part takes minutes and scrolls past anything
	// useful, so cap the listing by default. --count=0 still walks the whole range.
	defaultHistoryCount = 100
)

var commonPartFlags = []cli.Flag{
	&AliasStringFlag{
		cli.StringFlag{
			Name:     generalFlagPart,
			Aliases:  []string{generalFlagPartID, generalFlagPartName},
			Required: true,
		},
	},
	&AliasStringFlag{
		cli.StringFlag{
			Name:    generalFlagOrganization,
			Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
		},
	},
	&AliasStringFlag{
		cli.StringFlag{
			Name:    generalFlagLocation,
			Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
		},
	},
	&AliasStringFlag{
		cli.StringFlag{
			Name:    generalFlagMachine,
			Aliases: []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
		},
	},
}

var commonOtlpFlags = []cli.Flag{
	&cli.StringFlag{
		Name:        "endpoint",
		DefaultText: "localhost:4317",
		Usage:       "OTLP endpoint in host:port format",
	},
}

var commonPathFlags = []cli.Flag{
	&cli.StringFlag{
		Name:  "viam-home-dir",
		Usage: "location of the target machine's VIAM_HOME directory",
	},
}

// matches all uppercase characters that follow lowercase chars and aren't at the [0] index of a string.
// This is useful for converting camel case into kabob case when getting values out of a CLI Context
// based on a flag name, and putting them into a struct with a camel cased field name.
var matchAllCap = regexp.MustCompile("([a-z0-9])([A-Z])")

var commonFilterFlags = []cli.Flag{
	&cli.StringSliceFlag{
		Name:  dataFlagOrgIDs,
		Usage: "orgs filter",
	},
	&cli.StringSliceFlag{
		Name:  dataFlagLocationIDs,
		Usage: "locations filter",
	},
	&AliasStringFlag{
		cli.StringFlag{
			Name:    generalFlagMachineID,
			Aliases: []string{generalFlagAliasRobotID},
			Usage:   "machine id filter",
		},
	},
	&cli.StringFlag{
		Name:  generalFlagPartID,
		Usage: "part id filter",
	},
	&AliasStringFlag{
		cli.StringFlag{
			Name:    generalFlagMachineName,
			Aliases: []string{dataFlagAliasRobotName},
			Usage:   "machine name filter",
		},
	},
	&cli.StringFlag{
		Name:  generalFlagPartName,
		Usage: "part name filter",
	},
	&cli.StringFlag{
		Name:  dataFlagComponentType,
		Usage: "component type filter",
	},
	&cli.StringFlag{
		Name:  dataFlagComponentName,
		Usage: "component name filter",
	},
	&cli.StringFlag{
		Name:  generalFlagMethod,
		Usage: "method filter",
	},
	&cli.StringSliceFlag{
		Name:  dataFlagMimeTypes,
		Usage: "mime types filter",
	},
	&cli.StringFlag{
		Name:  generalFlagStart,
		Usage: "ISO-8601 timestamp in RFC3339 format indicating the start of the interval filter",
	},
	&cli.StringFlag{
		Name:  generalFlagEnd,
		Usage: "ISO-8601 timestamp in RFC3339 format indicating the end of the interval filter",
	},
	&cli.StringSliceFlag{
		Name:  dataFlagBboxLabels,
		Usage: "bbox labels filter. accepts string labels corresponding to bounding boxes within images",
	},
}

var dataTagByIDsFlags = []cli.Flag{
	&cli.StringSliceFlag{
		Name:     generalFlagTags,
		Usage:    "comma separated tags to add/remove to the data",
		Required: true,
	},
	&cli.StringSliceFlag{
		Name:     dataFlagBinaryDataIDs,
		Usage:    "comma separated binary data IDs",
		Required: true,
	},
}

var dataTagByFilterFlags = append([]cli.Flag{
	&cli.StringSliceFlag{
		Name:     generalFlagTags,
		Required: true,
		Usage:    "comma separated tags to add/remove to the data",
	},
	&cli.StringSliceFlag{
		Name: dataFlagFilterTags,
		Usage: "tags filter. " +
			"accepts 'tagged' for all tagged data, 'untagged' for all untagged data, or a list of tags for all data matching any of the tags",
	},
},
	commonFilterFlags...)

type emptyArgs struct{}

type globalArgs struct {
	BaseURL                 string
	Config                  string
	Debug                   bool
	Quiet                   bool
	Profile                 string
	DisableProfiles         bool
	CheckConnectionInterval time.Duration
}

func (ga *globalArgs) createLogger() logging.Logger {
	logger := logging.NewLogger("cli")
	if ga.Debug {
		logger.SetLevel(logging.DEBUG)
	} else {
		logger.SetLevel(logging.WARN)
	}
	return logger
}

func camelFormatName(name string) string {
	camelFormattedName := matchAllCap.ReplaceAllString(name, "${1}-${2}")
	return strings.ToLower(camelFormattedName)
}

func getValFromContext(name string, cmd *cli.Command) any {
	// some fuzzy searching is required here, because flags are typically in kebab case, but
	// params are typically in snake or camel case
	replacer := strings.NewReplacer("_", "-")
	dashFormattedName := replacer.Replace(strings.ToLower(name))

	value := cmd.Value(dashFormattedName)
	if value != nil {
		return value
	}

	return cmd.Value(camelFormatName(name))
}

// (erodkin) We don't support pointers in structs here. The problem is that when getting a value
// from a context for a supported flag, the context will default to populating with the zero value.
// When getting a value from the context, though, we currently have no way of know if that's going
// to a concrete value, going to a pointer and should be a nil value, or going to a pointer but should
// be a pointer to that default value.
func parseStructFromCtx[T any](cmd *cli.Command) T {
	var t T
	tValue := reflect.ValueOf(&t).Elem()
	tType := tValue.Type()
	for i := 0; i < tType.NumField(); i++ {
		field := tType.Field(i)
		if value := getValFromContext(field.Name, cmd); value != nil {
			if field.Type.Kind() == reflect.Slice {
				tValue.Field(i).Set(reflect.ValueOf(value))
			} else {
				// we're looking at an org flag, so supply default if none is passed
				if slices.Contains(
					[]string{generalFlagOrgID, generalFlagOrganization, generalFlagAliasOrg, generalFlagAliasOrgName},
					camelFormatName(field.Name),
				) {
					if val, isStr := value.(string); isStr {
						value = orgOrDefault(cmd, val)
					}
				}

				// we're looking at a location flag, so supply default if none is passed
				if slices.Contains(
					[]string{generalFlagLocation, generalFlagLocationID, generalFlagAliasLocationName},
					camelFormatName(field.Name),
				) {
					if val, isStr := value.(string); isStr {
						value = locationOrDefault(cmd, val)
					}
				}

				tValue.Field(i).Set(reflect.ValueOf(value))
			}
		}
	}

	return t
}

func getGlobalArgs(cmd *cli.Command) (*globalArgs, error) {
	if cmd == nil {
		return &globalArgs{}, nil
	}
	gArgs := parseStructFromCtx[globalArgs](cmd)
	// TODO(RSDK-9361) - currently nothing prevents a developer from creating globalArgs directly
	// and thereby bypassing this check. We should find a way to prevent direct creation and thereby
	// programmatically enforce compliance here.
	if gArgs.DisableProfiles && gArgs.Profile != "" {
		return nil, errors.New("profile specified with disable-profiles flag set")
	}

	return &gArgs, nil
}

func createActionCommandWithT[T any](f func(context.Context, *cli.Command, T) error) func(context.Context, *cli.Command) error {
	return func(ctx context.Context, cmd *cli.Command) error {
		t := parseStructFromCtx[T](cmd)
		return f(ctx, cmd, t)
	}
}

// createBeforeCommandWithT is like Action but returns a BeforeFunc-compatible
// signature (context.Context, error) instead of just error.
func createBeforeCommandWithT[T any](
	f func(context.Context, *cli.Command, T) error,
) func(context.Context, *cli.Command) (context.Context, error) {
	return func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
		t := parseStructFromCtx[T](cmd)
		return ctx, f(ctx, cmd, t)
	}
}

// mustBePositiveUint builds a flag Validator that rejects an explicit 0.
func mustBePositiveUint(flagName string) func(uint) error {
	return func(v uint) error {
		if v == 0 {
			return fmt.Errorf("--%s must be greater than 0", flagName)
		}
		return nil
	}
}

// createUsageText is a helper for formatting UsageTexts. The created UsageText
// contains "viam", the command, requiredFlags, "[other options]" if unrequiredOptions
// is true, "<command> [command options]" if subcommand is true, and all passed-in
// arguments in that order.
func createUsageText(command string, requiredFlags []string, unrequiredOptions, subcommand bool, arguments ...string) string {
	formatted := []string{"viam", "[global options]", command}
	for _, flag := range requiredFlags {
		formatted = append(formatted, fmt.Sprintf("--%s=<%s>", flag, flag))
	}
	if unrequiredOptions {
		if len(requiredFlags) == 0 {
			formatted = append(formatted, "[options]")
		} else {
			formatted = append(formatted, "[other options]")
		}
	}
	if subcommand {
		formatted = append(formatted, "<command> [command options]")
	}
	formatted = append(formatted, arguments...)
	return strings.Join(formatted, " ")
}

// formatAcceptedValues is a helper for formatting the usage text for flags that only accept certain values.
func formatAcceptedValues(description string, values ...string) string {
	joined := strings.Join(values, ", ")
	return fmt.Sprintf("%s. value(s) can be: [%s]", description, joined)
}

var app = &cli.Command{
	Name:                  "viam",
	Usage:                 "interact with your Viam machines",
	Before:                refreshSkillsBefore,
	UsageText:             "viam [global options] <command> [command options]",
	EnableShellCompletion: true,
	HideHelpCommand:       true,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:   baseURLFlag,
			Hidden: true,
			Usage:  "base URL of app",
		},
		// TODO(RSDK-9287) - this flag isn't used anywhere. Confirm that we actually need it,
		// get rid of it if we don't.
		&cli.StringFlag{
			Name:    configFlag,
			Aliases: []string{"c"},
			Usage:   "load configuration from `FILE`",
		},
		&cli.BoolFlag{
			Name:    debugFlag,
			Aliases: []string{"vvv"},
			Usage:   "enable debug logging",
		},
		&cli.BoolFlag{
			Name:    quietFlag,
			Value:   false,
			Aliases: []string{"q"},
			Usage:   "suppress warnings",
		},
		&cli.StringFlag{
			Name:  profileFlag,
			Usage: "specify a particular profile for the current command",
		},
		&cli.BoolFlag{
			Name:    disableProfilesFlag,
			Aliases: []string{"disable-profile"}, // for ease of use; not backwards compatibility related
			Usage:   "disable usage of profiles, falling back to default behavior",
		},
		&cli.DurationFlag{
			Name:  checkConnectionIntervalFlag,
			Usage: "check robot connection on this interval and close the client if a faulty connection cannot be repaired",
		},
	},
	Commands: []*cli.Command{
		{
			Name:      "defaults",
			Usage:     "set or clear default argument values",
			UsageText: createUsageText("defaults", nil, false, false),
			Commands: []*cli.Command{
				{
					Name:  "set-org",
					Usage: "set default organization argument",
					Flags: []cli.Flag{
						&AliasStringFlag{
							//nolint:nolintlint // obnoxiously the nolint syntax differs for custom rules
							// nolint:enforceorgoptional
							cli.StringFlag{
								Name:     generalFlagOrgID, // some functions require an ID, so we should do the same for defaults
								Required: true,
							},
						},
					},
					Action: createActionCommandWithT(defaultsSetOrgAction),
				},
				{
					Name:   "clear-org",
					Usage:  "clear default organization argument",
					Action: createActionCommandWithT(defaultsClearOrgAction),
				},
				{
					Name:  "set-location",
					Usage: "set default location argument",
					Flags: []cli.Flag{
						&AliasStringFlag{
							//nolint:nolintlint // obnoxiously the nolint syntax differs for custom rules
							// nolint:enforcelocationoptional
							cli.StringFlag{
								Name:     generalFlagLocationID, // some functions require an ID, so we should do the same for defaults
								Required: true,
							},
						},
					},
					Action: createActionCommandWithT(defaultsSetLocationAction),
				},
				{
					Name:   "clear-location",
					Usage:  "clear default location argument",
					Action: createActionCommandWithT(defaultsClearLocationAction),
				},
			},
		},
		{
			Name:      "traces",
			Usage:     "work with viam-server traces",
			UsageText: createUsageText("traces", nil, false, true),
			Commands: []*cli.Command{
				{
					Name:      "import-local",
					Usage:     "import traces from a local viam server trace file to an OTLP endpoint.",
					UsageText: createUsageText("traces import-local", nil, true, false, "<path>"),
					ArgsUsage: "<traces file>",
					Flags:     commonOtlpFlags,
					Action:    createActionCommandWithT(traceImportLocalAction),
				},
				{
					Name: "import-remote",
					Description: `
In order to use the import-remote command, the machine must have a valid shell type service.
Organization and location are required flags if using name (rather than ID) for the part.
Note: There is no progress meter while copying is in progress.
`,
					Usage:     "import traces from a remote viam machine to an OTLP endpoint.",
					UsageText: createUsageText("traces import-remote", []string{generalFlagPart}, true, false),
					Flags: lo.Flatten([][]cli.Flag{
						commonOtlpFlags,
						commonPartFlags,
						commonPathFlags,
					}),
					Action: createActionCommandWithT(traceImportRemoteAction),
				},
				{
					Name:      "print-local",
					Usage:     "print traces in a local file to the console",
					UsageText: createUsageText("traces print-local", nil, true, false, "<path>"),
					ArgsUsage: "<traces file>",
					Action:    createActionCommandWithT(tracePrintLocalAction),
				},
				{
					Name:      "print-remote",
					Usage:     "print traces from a remote viam machine to the console",
					UsageText: createUsageText("traces print-remote", []string{generalFlagPart}, true, false),
					Description: `
In order to use the print-remote command, the machine must have a valid shell type service.
Organization and location are required flags if using name (rather than ID) for the part.
Note: There is no progress meter while copying is in progress.
`,
					Flags: lo.Flatten([][]cli.Flag{
						commonPartFlags,
						commonPathFlags,
					}),
					Action: createActionCommandWithT(tracePrintRemoteAction),
				},
				{
					Name:      "get-remote",
					Usage:     "download traces from a viam machine and save them to disk",
					UsageText: createUsageText("traces get-remote", []string{generalFlagPart}, true, false, "[target]"),
					ArgsUsage: "[target]",
					Description: `
In order to use the get-remote command, the machine must have a valid shell type service.
Organization and location are required flags if using name (rather than ID) for the part.
If [target] is not specified then the traces file will be saved to the current working directory.
Note: There is no progress meter while copying is in progress.
`,
					Flags: lo.Flatten([][]cli.Flag{
						commonPartFlags,
						commonPathFlags,
					}),
					Action: createActionCommandWithT(traceGetRemoteAction),
				},
			},
		},
		{
			Name: "login",
			// NOTE(benjirewis): maintain `auth` as an alias for backward compatibility.
			Aliases:         []string{"auth"},
			Usage:           "login to app.viam.com",
			UsageText:       "viam [global options] login [options] [command] [command options]",
			HideHelpCommand: true,
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    loginFlagDisableBrowser,
					Aliases: []string{"no-browser"}, // ease of use alias, not related to backwards compatibility
					Usage:   "prevent opening the default browser during login",
				},
			},
			Action: createActionCommandWithT[loginActionArgs](LoginAction),
			Commands: []*cli.Command{
				{
					Name:      "print-access-token",
					Usage:     "print the access token associated with current credentials",
					UsageText: createUsageText("login print-access-token", nil, false, false),
					Action:    createActionCommandWithT[emptyArgs](PrintAccessTokenAction),
				},
				{
					Name:      "api-key",
					Usage:     "authenticate with an api key",
					UsageText: createUsageText("login api-key", []string{generalFlagKeyID, loginFlagKey}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagKeyID,
							Required: true,
							Usage:    "id of the key to authenticate with",
						},
						&cli.StringFlag{
							Name:     loginFlagKey,
							Required: true,
							Usage:    "key to authenticate with",
						},
					},
					Action: createActionCommandWithT[loginWithAPIKeyArgs](LoginWithAPIKeyAction),
				},
			},
		},
		{
			Name:      "logout",
			Usage:     "logout from current session",
			UsageText: createUsageText("logout", nil, false, false),
			Action:    createActionCommandWithT[emptyArgs](LogoutAction),
		},
		{
			Name:      "whoami",
			Usage:     "get currently logged-in user",
			UsageText: createUsageText("whoami", nil, false, false),
			Action:    createActionCommandWithT[emptyArgs](WhoAmIAction),
		},
		{
			Name:            "organizations",
			Aliases:         []string{"organization", "org"},
			Usage:           "work with organizations",
			UsageText:       createUsageText("organizations", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:            "auth-service",
					Usage:           "manage auth-service",
					UsageText:       createUsageText("organizations auth-service", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "enable",
							Usage:     "enable auth-service for OAuth applications",
							UsageText: createUsageText("organizations auth-service enable", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "organization ID tied to OAuth applications",
								},
							},
							Action: createActionCommandWithT[enableAuthServiceArgs](EnableAuthServiceAction),
						},
						{
							Name:      "disable",
							Usage:     "disable auth-service for OAuth applications",
							UsageText: createUsageText("organizations auth-service disable", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "organization ID tied to OAuth applications",
								},
							},
							Before: createBeforeCommandWithT[disableAuthServiceArgs](DisableAuthServiceConfirmation),
							Action: createActionCommandWithT[disableAuthServiceArgs](DisableAuthServiceAction),
						},
						{
							Name:            "oauth-app",
							Usage:           "manage the OAuth applications for an organization",
							UsageText:       createUsageText("organizations auth-service oauth-app", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:  "delete",
									Usage: "delete an OAuth application",
									UsageText: createUsageText(
										"organizations auth-service oauth-app delete", []string{generalFlagOrgID, oauthAppFlagClientID}, false, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "organization ID tied to the OAuth application",
										},
										&cli.StringFlag{
											Name:     oauthAppFlagClientID,
											Required: true,
											Usage:    "client ID of the OAuth application to delete",
										},
									},
									Before: createBeforeCommandWithT[deleteOAuthAppArgs](DeleteOAuthAppConfirmation),
									Action: createActionCommandWithT[deleteOAuthAppArgs](DeleteOAuthAppAction),
								},
								{
									Name:      "list",
									Usage:     "list oauth applications for an organization",
									UsageText: createUsageText("organizations auth-service oauth-app list", []string{generalFlagOrgID}, false, false),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "the org to get applications for",
										},
									},
									Action: createActionCommandWithT[listOAuthAppsArgs](ListOAuthAppsAction),
								},
								{
									Name:  "read",
									Usage: "read the OAuth configuration details",
									UsageText: createUsageText(
										"organizations auth-service oauth-app read", []string{generalFlagOrgID, oauthAppFlagClientID}, false, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "organization ID that is tied to the OAuth application",
										},
										&cli.StringFlag{
											Name:     oauthAppFlagClientID,
											Usage:    "id for the OAuth application",
											Required: true,
										},
									},
									Action: createActionCommandWithT[readOAuthAppArgs](ReadOAuthAppAction),
								},
								{
									Name:  "update",
									Usage: "update an OAuth application",
									UsageText: createUsageText(
										"organizations auth-service oauth-app update", []string{generalFlagOrgID, oauthAppFlagClientID}, true, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "organization ID that is tied to the OAuth application",
										},
										&cli.StringFlag{
											Name:     oauthAppFlagClientID,
											Usage:    "id for the OAuth application to be updated",
											Required: true,
										},
										&cli.StringFlag{
											Name:  oauthAppFlagClientName,
											Usage: "updated name for the OAuth application",
										},
										&cli.StringFlag{
											Name: oauthAppFlagClientAuthentication,
											Usage: formatAcceptedValues(
												"updated client authentication policy for the OAuth application",
												string(ClientAuthenticationUnspecified), string(ClientAuthenticationRequired),
												string(ClientAuthenticationNotRequired), string(ClientAuthenticationNotRequiredWhenUsingPKCE),
											),
											Value: unspecified,
										},
										&cli.StringFlag{
											Name: oauthAppFlagURLValidation,
											Usage: formatAcceptedValues(
												"updated url validation for the OAuth application",
												string(URLValidationUnspecified), string(URLValidationExactMatch), string(URLValidationAllowWildcards),
											),
											Value: unspecified,
										},
										&cli.StringFlag{
											Name: oauthAppFlagPKCE,
											Usage: formatAcceptedValues(
												"updated pkce for the OAuth application",
												string(PKCEUnspecified), string(PKCERequired), string(PKCENotRequired), string(PKCENotRequiredWhenUsingClientAuthentication),
											),
											Value: unspecified,
										},
										&cli.StringSliceFlag{
											Name:  oauthAppFlagOriginURIs,
											Usage: "updated comma-separated origin uris for the OAuth application",
										},
										&cli.StringSliceFlag{
											Name:  oauthAppFlagRedirectURIs,
											Usage: "updated comma separated redirect uris for the OAuth application",
										},
										&cli.StringFlag{
											Name:     oauthAppFlagInviteRedirectURI,
											Usage:    "redirect uri to send users after they accept an org invite",
											Required: false,
										},
										&cli.StringFlag{
											Name:  oauthAppFlagLogoutURI,
											Usage: "updated logout uri for the OAuth application",
										},
										&cli.StringSliceFlag{
											Name: oauthAppFlagEnabledGrants,
											Usage: formatAcceptedValues(
												"updated comma separated enabled grants for the OAuth application",
												string(EnabledGrantUnspecified), string(EnabledGrantRefreshToken), string(EnabledGrantPassword),
												string(EnabledGrantImplicit), string(EnabledGrantDeviceCode), string(EnabledGrantAuthorizationCode),
											),
										},
									},
									Action: createActionCommandWithT[updateOAuthAppArgs](UpdateOAuthAppAction),
								},
								{
									Name:  "create",
									Usage: "create an OAuth application",
									UsageText: createUsageText("organizations auth-serice oauth-app create",
										[]string{
											generalFlagOrgID, oauthAppFlagClientAuthentication, oauthAppFlagURLValidation, oauthAppFlagPKCE,
											oauthAppFlagRedirectURIs, oauthAppFlagLogoutURI, oauthAppFlagEnabledGrants,
										},
										true, false),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "organization ID that is tied to the OAuth application",
										},
										&cli.StringFlag{
											Name:  oauthAppFlagClientName,
											Usage: "name for the OAuth application",
										},
										&cli.StringFlag{
											Name: oauthAppFlagClientAuthentication,
											Usage: formatAcceptedValues(
												"client authentication policy for the OAuth application",
												string(ClientAuthenticationUnspecified), string(ClientAuthenticationRequired),
												string(ClientAuthenticationNotRequired), string(ClientAuthenticationNotRequiredWhenUsingPKCE),
											),
											Required: true,
										},
										&cli.StringFlag{
											Name: oauthAppFlagURLValidation,
											Usage: formatAcceptedValues(
												"url validation for the OAuth application",
												string(URLValidationUnspecified), string(URLValidationExactMatch), string(URLValidationAllowWildcards),
											),
											Required: true,
										},
										&cli.StringFlag{
											Name: oauthAppFlagPKCE,
											Usage: formatAcceptedValues(
												"pkce for the OAuth application",
												string(PKCEUnspecified), string(PKCERequired), string(PKCENotRequired), string(PKCENotRequiredWhenUsingClientAuthentication),
											),
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:  oauthAppFlagOriginURIs,
											Usage: "comma-separated origin uris for the OAuth application",
										},
										&cli.StringSliceFlag{
											Name:     oauthAppFlagRedirectURIs,
											Usage:    "comma-separated redirect uris for the OAuth application, requires at least one.",
											Required: true,
										},
										&cli.StringFlag{
											Name:     oauthAppFlagInviteRedirectURI,
											Usage:    "redirect uri to send users after they accept an org invite",
											Required: false,
										},
										&cli.StringFlag{
											Name:     oauthAppFlagLogoutURI,
											Usage:    "logout uri for the OAuth application",
											Required: true,
										},
										&cli.StringSliceFlag{
											Name: oauthAppFlagEnabledGrants,
											Usage: formatAcceptedValues(
												"comma-separated enabled grants for the OAuth application",
												string(EnabledGrantUnspecified), string(EnabledGrantRefreshToken), string(EnabledGrantPassword),
												string(EnabledGrantImplicit), string(EnabledGrantDeviceCode), string(EnabledGrantAuthorizationCode),
											),
											Required: true,
										},
									},
									Action: createActionCommandWithT[createOAuthAppArgs](CreateOAuthAppAction),
								},
							},
						},
					},
				},
				{
					Name:      "list",
					Usage:     "list organizations for the current user",
					UsageText: createUsageText("organizations list", nil, true, false),
					Flags:     []cli.Flag{outputFormatFlag()},
					Action:    createActionCommandWithT[listOrganizationsArgs](ListOrganizationsAction),
				},
				{
					Name:            "logo",
					Usage:           "manage the logo for an organization",
					UsageText:       createUsageText("organizations logo", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "set",
							Usage:     "set the logo for an organization from a local file",
							UsageText: createUsageText("organizations logo set", []string{generalFlagOrgID, organizationFlagLogoPath}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to set the logo for",
								},
								&cli.StringFlag{
									Name:     organizationFlagLogoPath,
									Required: true,
									Usage:    "the file path of the logo to set for the organization. This must be a png file.",
								},
							},
							Action: createActionCommandWithT[organizationsLogoSetArgs](OrganizationLogoSetAction),
						},
						{
							Name:      "get",
							Usage:     "get the logo for an organization",
							UsageText: createUsageText("organizations logo get", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to get the logo for",
								},
							},
							Action: createActionCommandWithT[organizationsLogoGetArgs](OrganizationsLogoGetAction),
						},
					},
				},
				{
					Name:            "support-email",
					Usage:           "manage the support email for an organization",
					UsageText:       createUsageText("organizations support-email", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:  "set",
							Usage: "set the support email for an organization",
							UsageText: createUsageText(
								"organizations support-email set", []string{generalFlagOrgID, organizationFlagSupportEmail}, false, false,
							),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to set the support email for",
								},
								&cli.StringFlag{
									Name:     organizationFlagSupportEmail,
									Required: true,
									Usage:    "the support email to set for the organization",
								},
							},
							Action: createActionCommandWithT[organizationsSupportEmailSetArgs](OrganizationsSupportEmailSetAction),
						},
						{
							Name:      "get",
							Usage:     "get the support email for an organization",
							UsageText: createUsageText("organizations support-email get", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to get the support email for",
								},
							},
							Action: createActionCommandWithT[organizationsSupportEmailGetArgs](OrganizationsSupportEmailGetAction),
						},
					},
				},
				{
					Name:            "billing-service",
					Usage:           "manage the organizations billing service",
					UsageText:       createUsageText("organizations billing-service", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "get-config",
							Usage:     "get the billing service config for an organization",
							UsageText: createUsageText("organizations billing-service get-config", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to get the billing config for",
								},
							},
							Action: createActionCommandWithT[getBillingConfigArgs](GetBillingConfigAction),
						},
						{
							Name:      "disable",
							Usage:     "disable the billing service for an organization",
							UsageText: createUsageText("organizations billing-service disable", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to disable the billing service for",
								},
							},
							Action: createActionCommandWithT[organizationDisableBillingServiceArgs](OrganizationDisableBillingServiceAction),
						},
						{
							Name:  "update",
							Usage: "update the billing service update for an organization",
							UsageText: createUsageText(
								"organizations billing-service update", []string{generalFlagOrgID, generalFlagAddress}, false, false,
							),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to update the billing service for",
								},
								&cli.StringFlag{
									Name:     generalFlagAddress,
									Required: true,
									Usage:    "the stringified address that follows the pattern: line1, line2 (optional), city, state, zipcode",
								},
							},
							Action: createActionCommandWithT[updateBillingServiceArgs](UpdateBillingServiceAction),
						},
						{
							Name:  "enable",
							Usage: "enable the billing service for an organization",
							UsageText: createUsageText(
								"organizations billing-service enable", []string{generalFlagOrgID, generalFlagAddress}, false, false,
							),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "the org to enable the billing service for",
								},
								&cli.StringFlag{
									Name:     generalFlagAddress,
									Required: true,
									Usage:    "the stringified address that follows the pattern: line1, line2 (optional), city, state, zipcode",
								},
							},
							Action: createActionCommandWithT[organizationEnableBillingServiceArgs](OrganizationEnableBillingServiceAction),
						},
					},
				},
				{
					Name:            "api-key",
					Usage:           "work with an organization's api keys",
					UsageText:       createUsageText("organizations api-key", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "create",
							Usage:     "create an api key for your organization",
							UsageText: createUsageText("organizations api-key create", []string{generalFlagOrgID}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:        generalFlagOrgID,
									Usage:       "the org to create an api key for",
									DefaultText: "the default org set with `viam defaults set-org`",
								},
								&cli.StringFlag{
									Name:        generalFlagName,
									Usage:       "the name of the key",
									DefaultText: "login info with current time",
								},
							},
							Action: createActionCommandWithT[organizationsAPIKeyCreateArgs](OrganizationsAPIKeyCreateAction),
						},
					},
				},
				{
					Name: "firebase-config",
					Usage: "manage Firebase configurations for push notifications " +
						"(organization owner only)",
					UsageText:       createUsageText("organizations firebase-config", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:  "set",
							Usage: "upload a Firebase config JSON for a specific app ID",
							UsageText: createUsageText("organizations firebase-config set",
								[]string{generalFlagOrgID, "app-id", firebaseConfigFlagPath}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "organization ID",
								},
								&cli.StringFlag{
									Name:     "app-id",
									Required: true,
									Usage:    "app ID (e.g., com.example.myapp)",
								},
								&cli.StringFlag{
									Name:     firebaseConfigFlagPath,
									Required: true,
									Usage:    "path to the Firebase config JSON file",
								},
							},
							Action: createActionCommandWithT[setFirebaseConfigArgs](SetFirebaseConfigAction),
						},
						{
							Name:  "read",
							Usage: "read Firebase config metadata for an organization",
							UsageText: createUsageText("organizations firebase-config read",
								[]string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "organization ID",
								},
							},
							Action: createActionCommandWithT[readFirebaseConfigArgs](ReadFirebaseConfigAction),
						},
						{
							Name:  "delete",
							Usage: "delete a Firebase config for a specific app ID",
							UsageText: createUsageText("organizations firebase-config delete",
								[]string{generalFlagOrgID, "app-id"}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "organization ID",
								},
								&cli.StringFlag{
									Name:     "app-id",
									Required: true,
									Usage:    "app ID (e.g., com.example.myapp)",
								},
							},
							Action: createActionCommandWithT[deleteFirebaseConfigArgs](DeleteFirebaseConfigAction),
						},
					},
				},
			},
		},
		{
			Name:            "locations",
			Aliases:         []string{"location"},
			Usage:           "work with locations",
			UsageText:       createUsageText("locations", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:  "list",
					Usage: "list locations for the current user",
					// use custom usage text to show default organization flag usage even if it isn't required
					UsageText: "viam [global options] locations list [--organization=<organization>] [--format=<text|json>]",
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagOrganization,
								Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								DefaultText: "the org set by `viam defaults set-org` if it exists, else the first one alphabetically",
							},
						},
						outputFormatFlag(),
					},
					Action: createActionCommandWithT[listLocationsArgs](ListLocationsAction),
				},
				{
					Name:      "api-key",
					Usage:     "work with an api-key for your location",
					UsageText: createUsageText("locations api-key", nil, false, true),
					Commands: []*cli.Command{
						{
							Name:      "create",
							Usage:     "create an api key for your location",
							UsageText: createUsageText("locations api-key create", []string{generalFlagLocationID}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:        generalFlagLocationID,
									Usage:       "id of the location to create an api-key for",
									DefaultText: "the default location set with `viam defaults set-location`",
								},
								&cli.StringFlag{
									Name:  generalFlagName,
									Usage: "the name of the key (defaults to your login info with the current time)",
								},
								&cli.StringFlag{
									Name:        generalFlagOrgID,
									Usage:       "the org-id to attach the key to",
									DefaultText: "will attempt to attach key to the org of the location if only one org is attached to the location",
								},
							},
							Action: createActionCommandWithT[locationAPIKeyCreateArgs](LocationAPIKeyCreateAction),
						},
						{
							Name:      "delete",
							Usage:     "delete an api key for your location",
							UsageText: createUsageText("locations api-key delete", []string{generalFlagKeyID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagKeyID,
									Required: true,
									Usage:    "id of the api-key to delete",
								},
							},
							Action: createActionCommandWithT[apiKeyDeleteArgs](APIKeyDeleteAction),
						},
					},
				},
			},
		},
		{
			Name:            "profiles",
			Usage:           "work with CLI profiles",
			UsageText:       createUsageText("profiles", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "update",
					Usage:     "update an existing profile for authentication, or add it if it doesn't exist",
					UsageText: createUsageText("profiles update", []string{profileFlagName, generalFlagKeyID, loginFlagKey}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     profileFlagName,
							Required: true,
							Usage:    "name of the profile to update",
						},
						&cli.StringFlag{
							Name:     generalFlagKeyID,
							Required: true,
							Usage:    "id of the profile's API key",
						},
						&cli.StringFlag{
							Name:     loginFlagKey,
							Required: true,
							Usage:    "the profile's API key",
						},
					},
					Action: createActionCommandWithT[addOrUpdateProfileArgs](UpdateProfileAction),
				},
				{
					Name:      "add",
					Usage:     "add a new profile for authentication (errors if the profile already exists)",
					UsageText: createUsageText("profiles add", []string{profileFlagName, generalFlagKeyID, loginFlagKey}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     profileFlagName,
							Required: true,
							Usage:    "name of the profile to add",
						},
						&cli.StringFlag{
							Name:     generalFlagKeyID,
							Required: true,
							Usage:    "id of the profile's API key",
						},
						&cli.StringFlag{
							Name:     loginFlagKey,
							Required: true,
							Usage:    "the profile's API key",
						},
					},
					Action: createActionCommandWithT[addOrUpdateProfileArgs](AddProfileAction),
				},
				{
					Name:      "list",
					Usage:     "list all existing profiles by name",
					UsageText: createUsageText("profiles list", nil, false, false),
					Action:    createActionCommandWithT[emptyArgs](ListProfilesAction),
				},
				{
					Name:      "remove",
					Usage:     "remove an authentication profile",
					UsageText: createUsageText("profiles remove", []string{profileFlagName}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     profileFlagName,
							Required: true,
							Usage:    "name of the profile to remove",
						},
					},
					Action: createActionCommandWithT[removeProfileArgs](RemoveProfileAction),
				},
			},
		},
		{
			Name:            "data",
			Usage:           "work with data",
			UsageText:       createUsageText("data", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:            "export",
					Usage:           "download data from Viam cloud",
					UsageText:       createUsageText("data export", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:            "binary",
							Usage:           "download binary data",
							UsageText:       createUsageText("data export binary", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:            "filter",
									Usage:           "download binary data using filters",
									UsageText:       createUsageText("data export binary filter", []string{generalFlagDestination}, true, false),
									HideHelpCommand: true,
									Flags: append([]cli.Flag{
										&cli.StringFlag{
											Name:      generalFlagDestination,
											Required:  true,
											Usage:     "output directory for downloaded data",
											TakesFile: true,
										},
										&cli.UintFlag{
											Name:      dataFlagParallelDownloads,
											Usage:     "number of download requests to make in parallel",
											Value:     defaultParallelBinaryDownloads,
											Validator: mustBePositiveUint(dataFlagParallelDownloads),
										},
										&cli.UintFlag{
											Name:  dataFlagTimeout,
											Usage: "number of seconds to wait for large file downloads",
											Value: 30,
										},
										&cli.StringSliceFlag{
											Name:  generalFlagTags,
											Usage: "tags filter. accepts 'tagged' for all tagged data, 'untagged' for all untagged data, or a list of tags",
										},
									}, commonFilterFlags...),
									Action: createActionCommandWithT[dataExportBinaryArgs](DataExportBinaryAction),
								},
								{
									Name:            "ids",
									Usage:           "download binary data by specific IDs",
									UsageText:       createUsageText("data export binary ids", []string{generalFlagDestination, dataFlagBinaryDataIDs}, true, false),
									HideHelpCommand: true,
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:      generalFlagDestination,
											Required:  true,
											Usage:     "output directory for downloaded data",
											TakesFile: true,
										},
										&cli.UintFlag{
											Name:  dataFlagTimeout,
											Usage: "number of seconds to wait for large file downloads",
											Value: 30,
										},
										&cli.StringSliceFlag{
											Name:     dataFlagBinaryDataIDs,
											Required: true,
											Usage:    "binary data ids to query for. accepts a single binary data id or list of comma-separated binary data ids",
										},
									},
									Action: createActionCommandWithT[dataExportBinaryIDsArgs](DataExportBinaryIDsAction),
								},
							},
						},
						{
							Name:  "tabular",
							Usage: "download tabular data",
							UsageText: createUsageText("data export tabular", []string{
								generalFlagDestination,
								generalFlagPartID,
								generalFlagResourceName,
								generalFlagResourceSubtype,
								generalFlagMethod,
							}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:      generalFlagDestination,
									Required:  true,
									Usage:     "output directory for downloaded data",
									TakesFile: true,
								},
								&cli.StringFlag{
									Name:     generalFlagPartID,
									Required: true,
									Usage:    "part id",
								},
								&cli.StringFlag{
									Name:     generalFlagResourceName,
									Required: true,
									Usage:    "resource name (sometimes called 'component name')",
								},
								&cli.StringFlag{
									Name:     generalFlagResourceSubtype,
									Required: true,
									Usage:    "resource subtype (sometimes called 'component type')",
								},
								&cli.StringFlag{
									Name:     generalFlagMethod,
									Required: true,
									Usage:    "method name",
								},
								&cli.StringFlag{
									Name:  "start",
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the start of the interval",
								},
								&cli.StringFlag{
									Name:  "end",
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the end of the interval",
								},
								&cli.StringFlag{
									Name:  "additional-params",
									Usage: "additional parameters to pass to the tabular data export query. accepts a JSON string of key-value pairs",
								},
							},
							Action: createActionCommandWithT[dataExportTabularArgs](DataExportTabularAction),
						},
					},
				},
				{
					Name:            "query",
					Usage:           "query data from Viam cloud",
					UsageText:       createUsageText("data query", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:            "tabular",
							Usage:           "query tabular data using SQL or MQL",
							UsageText:       createUsageText("data query tabular", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:      "sql",
									Usage:     "query tabular data using SQL",
									UsageText: createUsageText("data query tabular sql", []string{dataFlagSQL}, true, false),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:        generalFlagOrgID,
											Usage:       "organization ID",
											DefaultText: "default-org value if set",
										},
										&cli.StringFlag{
											Name:     dataFlagSQL,
											Required: true,
											Usage:    "SQL statement to query the organization's tabular data",
										},
										&cli.StringFlag{
											Name:      generalFlagDestination,
											Usage:     "output directory for query results; prints to stdout if omitted",
											TakesFile: true,
										},
									},
									Action: createActionCommandWithT[dataQuerySQLArgs](DataQuerySQLAction),
								},
								{
									Name:  "mql",
									Usage: "query tabular data using MQL",
									UsageText: createUsageText("data query tabular mql",
										nil, true, false,
										fmt.Sprintf("[--%s=<%s> | --%s=<%s>]",
											dataFlagMQL, dataFlagMQL,
											dataFlagMQLFile, dataFlagMQLFile),
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:        generalFlagOrgID,
											Usage:       "organization ID",
											DefaultText: "default-org value if set",
										},
										&cli.StringFlag{
											Name:  dataFlagMQL,
											Usage: "MQL query to query the organization's tabular data",
										},
										&cli.StringFlag{
											Name:  dataFlagMQLFile,
											Usage: "path to a JSON file containing the MQL query",
										},
										&cli.StringFlag{
											Name:  dataFlagDataSourceType,
											Usage: formatAcceptedValues("data source to query against", tabularDataByMQLDataSourceTypes...),
										},
										&cli.StringFlag{
											Name: dataFlagPipelineID,
											Usage: fmt.Sprintf("pipeline ID to query; one of --%s or --%s is required when --%s=%s",
												dataFlagPipelineID, dataFlagPipelineName, dataFlagDataSourceType, pipelineSinkDataSourceType),
										},
										&cli.StringFlag{
											Name: dataFlagPipelineName,
											Usage: fmt.Sprintf("pipeline name to query; one of --%s or --%s is required when --%s=%s",
												dataFlagPipelineID, dataFlagPipelineName, dataFlagDataSourceType, pipelineSinkDataSourceType),
										},
										&cli.StringFlag{
											Name:      generalFlagDestination,
											Usage:     "output directory for query results; prints to stdout if omitted",
											TakesFile: true,
										},
									},
									Action: createActionCommandWithT[dataQueryMQLArgs](DataQueryMQLAction),
								},
							},
						},
						{
							Name:            "binary",
							Usage:           "query binary data",
							UsageText:       createUsageText("data query binary", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:      "filter",
									Usage:     "query binary data by filter (returns metadata only)",
									UsageText: createUsageText("data query binary filter", nil, true, false),
									Flags: append([]cli.Flag{
										&cli.StringFlag{
											Name:      generalFlagDestination,
											Usage:     "output directory for query results; prints to stdout if omitted",
											TakesFile: true,
										},
										&cli.UintFlag{
											Name:  dataFlagLimit,
											Usage: "maximum number of results to return; 0 returns all matches",
										},
									}, commonFilterFlags...),
									Action: createActionCommandWithT[dataQueryBinaryArgs](DataQueryBinaryAction),
								},
							},
						},
					},
				},
				{
					Name:            "delete",
					Usage:           "delete data from Viam cloud",
					UsageText:       createUsageText("data delete", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "binary",
							Usage:     "delete binary data from Viam cloud",
							UsageText: createUsageText("data delete binary", []string{dataFlagOrgIDs, generalFlagStart, generalFlagEnd}, true, false),
							Flags: []cli.Flag{
								&cli.StringSliceFlag{
									Name:     dataFlagOrgIDs,
									Required: true,
									Usage:    "orgs filter",
								},
								&cli.StringFlag{
									Name:     generalFlagStart,
									Required: true,
									Usage:    "ISO-8601 timestamp in RFC3339 format indicating the start of the interval filter",
								},
								&cli.StringFlag{
									Name:     generalFlagEnd,
									Required: true,
									Usage:    "ISO-8601 timestamp in RFC3339 format indicating the end of the interval filter",
								},
								&cli.StringSliceFlag{
									Name:  dataFlagLocationIDs,
									Usage: "locations filter",
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachineID,
										Aliases: []string{generalFlagAliasRobotID},
										Usage:   "machine id filter",
									},
								},
								&cli.StringFlag{
									Name:  generalFlagPartID,
									Usage: "part id filter",
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachineName,
										Aliases: []string{dataFlagAliasRobotName},
										Usage:   "machine name filter",
									},
								},
								&cli.StringFlag{
									Name:  generalFlagPartName,
									Usage: "part name filter",
								},
								&cli.StringFlag{
									Name:  dataFlagComponentType,
									Usage: "component type filter",
								},
								&cli.StringFlag{
									Name:  dataFlagComponentName,
									Usage: "component name filter",
								},
								&cli.StringFlag{
									Name:  generalFlagMethod,
									Usage: "method filter",
								},
								&cli.StringSliceFlag{
									Name:  dataFlagMimeTypes,
									Usage: "mime types filter",
								},
								&cli.StringSliceFlag{
									Name: dataFlagBboxLabels,
									Usage: "bbox labels filter. " +
										"accepts string labels corresponding to bounding boxes within images",
								},
							},
							Action: createActionCommandWithT[emptyArgs](DataDeleteBinaryAction),
						},
						{
							Name:      "tabular",
							Usage:     "delete tabular data from Viam cloud",
							UsageText: createUsageText("data delete tabular", []string{generalFlagOrgID, dataFlagDeleteTabularDataOlderThanDays}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org id",
								},
								&cli.IntFlag{
									Name:     dataFlagDeleteTabularDataOlderThanDays,
									Usage:    "delete any tabular data that is older than X calendar days before now. 0 deletes all data.",
									Required: true,
								},
							},
							Action: createActionCommandWithT[dataDeleteTabularArgs](DataDeleteTabularAction),
						},
					},
				},
				{
					Name:            "sequence",
					Usage:           "work with sequences of captured data",
					UsageText:       createUsageText("data sequence", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:  "create",
							Usage: "create a sequence spanning a time range of data captured on a part",
							UsageText: createUsageText("data sequence create",
								[]string{generalFlagPartID, sequenceFlagResources, generalFlagStart, generalFlagEnd}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagPartID,
									Required: true,
									Usage:    "part ID the sequence's data was captured on",
								},
								&cli.StringSliceFlag{
									Name:     sequenceFlagResources,
									Required: true,
									Usage: "resources in the sequence, each as <resource-name>:<method> " +
										"(e.g. camera-1:ReadImage, or remote1:camera-1:ReadImage for a remote resource); " +
										"repeat the flag or comma-separate values",
								},
								&cli.StringFlag{
									Name:     generalFlagStart,
									Required: true,
									Usage:    "ISO-8601 timestamp in RFC3339 format indicating the start of the sequence",
								},
								&cli.StringFlag{
									Name:     generalFlagEnd,
									Required: true,
									Usage:    "ISO-8601 timestamp in RFC3339 format indicating the end of the sequence",
								},
								&cli.StringSliceFlag{
									Name:  generalFlagTags,
									Usage: "tags to apply to the sequence",
								},
							},
							Action: createActionCommandWithT[dataSequenceCreateArgs](DataSequenceCreateAction),
						},
						{
							Name:      "get",
							Usage:     "get a sequence by ID",
							UsageText: createUsageText("data sequence get", []string{sequenceFlagSequenceID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     sequenceFlagSequenceID,
									Required: true,
									Usage:    "ID of the sequence",
								},
							},
							Action: createActionCommandWithT[dataSequenceGetArgs](DataSequenceGetAction),
						},
						{
							Name:  "update",
							Usage: "update a sequence; only the fields whose flags are passed are changed",
							UsageText: createUsageText("data sequence update",
								[]string{sequenceFlagSequenceID}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     sequenceFlagSequenceID,
									Required: true,
									Usage:    "ID of the sequence to update",
								},
								&cli.StringSliceFlag{
									Name: sequenceFlagResources,
									Usage: "replaces the sequence's full resource list, each as <resource-name>:<method> " +
										"(remote resources as <remote>:<resource-name>:<method>); " +
										"repeat the flag or comma-separate values",
								},
								&cli.StringSliceFlag{
									Name:  generalFlagTags,
									Usage: "replaces the sequence's tags; pass \"\" to clear them",
								},
								&cli.StringFlag{
									Name:  generalFlagStart,
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the new start of the sequence",
								},
								&cli.StringFlag{
									Name:  generalFlagEnd,
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the new end of the sequence",
								},
							},
							Action: createActionCommandWithT[dataSequenceUpdateArgs](DataSequenceUpdateAction),
						},
						{
							Name:      "delete",
							Usage:     "delete sequences by ID",
							UsageText: createUsageText("data sequence delete", []string{sequenceFlagSequenceIDs}, false, false),
							Flags: []cli.Flag{
								&cli.StringSliceFlag{
									Name:     sequenceFlagSequenceIDs,
									Required: true,
									Usage:    "IDs of the sequences to delete",
								},
							},
							Action: createActionCommandWithT[dataSequenceDeleteArgs](DataSequenceDeleteAction),
						},
					},
				},
				{
					Name:            "database",
					Usage:           "interact with a MongoDB Atlas Data Federation instance",
					UsageText:       createUsageText("data database", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "configure",
							Usage:     "configures a database user for the Viam org's MongoDB Atlas Data Federation instance",
							UsageText: createUsageText("data database configure", []string{generalFlagOrgID, dataFlagDatabasePassword}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org ID for the database user being configured",
								},
								&cli.StringFlag{
									Name:     dataFlagDatabasePassword,
									Usage:    "password for the database user being configured",
									Required: true,
								},
							},
							Before: createBeforeCommandWithT[dataConfigureDatabaseUserArgs](DataConfigureDatabaseUserConfirmation),
							Action: createActionCommandWithT[dataConfigureDatabaseUserArgs](DataConfigureDatabaseUser),
						},
						{
							Name:      "hostname",
							Usage:     "gets the hostname to access a MongoDB Atlas Data Federation Instance",
							UsageText: createUsageText("data database hostname", []string{generalFlagOrgID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org ID for the database user",
								},
							},
							Action: createActionCommandWithT[dataGetDatabaseConnectionArgs](DataGetDatabaseConnection),
						},
					},
				},
				{
					Name:            "tag",
					Usage:           "tag binary data by filter or ids",
					UsageText:       createUsageText("data tag", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:            "ids",
							Usage:           "adds or removes tags from binary data by binary data ids for a given org and location",
							UsageText:       createUsageText("data tag ids", nil, true, false),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:  "add",
									Usage: "adds tags to binary data by binary data ids for a given org and location",
									UsageText: createUsageText(
										"data tag ids add", []string{generalFlagTags, dataFlagBinaryDataIDs}, false, false,
									),
									Flags:  dataTagByIDsFlags,
									Action: createActionCommandWithT[dataTagByIDsArgs](DataTagActionByIDs),
								},
								{
									Name:  "remove",
									Usage: "removes tags from binary data by binary data ids for a given org and location",
									UsageText: createUsageText(
										"data tag ids remove", []string{generalFlagTags, dataFlagBinaryDataIDs}, false, false,
									),
									Flags:  dataTagByIDsFlags,
									Action: createActionCommandWithT[dataTagByIDsArgs](DataTagActionByIDs),
								},
							},
						},
						{
							Name:            "filter",
							Usage:           "adds or removes tags from binary data by filter",
							UsageText:       createUsageText("data tag filter", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:      "add",
									Usage:     "adds tags to binary data by filter",
									UsageText: createUsageText("data tag filter add", []string{generalFlagTags}, false, false),
									Flags:     dataTagByFilterFlags,
									Action:    createActionCommandWithT[dataTagByFilterArgs](DataTagActionByFilter),
								},
								{
									Name:      "remove",
									Usage:     "removes tags from binary data by filter",
									UsageText: createUsageText("data tag filter remove", []string{generalFlagTags}, false, false),
									Flags:     dataTagByFilterFlags,
									Action:    createActionCommandWithT[dataTagByFilterArgs](DataTagActionByFilter),
								},
							},
						},
					},
				},
				{
					Name:            "index",
					Usage:           "manage indexes for hot data and pipeline sink collections",
					UsageText:       createUsageText("data index", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:  "create",
							Usage: "create an index for a data collection",
							UsageText: createUsageText(
								"data index create", []string{generalFlagOrgID, dataFlagCollectionType, dataFlagIndexSpecFile}, true, false,
							),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org ID of the data collection",
								},
								&cli.StringFlag{
									Name:     dataFlagCollectionType,
									Required: true,
									Usage:    formatAcceptedValues("collection type", hotStorageDataSourceType, pipelineSinkDataSourceType),
								},
								&cli.StringFlag{
									Name:     dataFlagPipelineName,
									Required: false,
									Usage:    "name of the pipeline associated with the index when collection type is 'pipeline-sink'",
								},
								&cli.StringFlag{
									Name:      dataFlagIndexSpecFile,
									Required:  true,
									Usage:     "path to index specification JSON file",
									TakesFile: true,
								},
							},
							Action: createActionCommandWithT[createCustomIndexArgs](CreateCustomIndexAction),
						},
						{
							Name:      "delete",
							Usage:     "delete an index from a data collection",
							UsageText: createUsageText("data index delete", []string{generalFlagOrgID, dataFlagCollectionType, dataFlagIndexName}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org ID of the data collection",
								},
								&cli.StringFlag{
									Name:     dataFlagCollectionType,
									Required: true,
									Usage:    formatAcceptedValues("collection type", hotStorageDataSourceType, pipelineSinkDataSourceType),
								},
								&cli.StringFlag{
									Name:     dataFlagPipelineName,
									Required: false,
									Usage:    "name of the pipeline associated with the index when collection type is 'pipeline-sink'",
								},
								&cli.StringFlag{
									Name:     dataFlagIndexName,
									Required: true,
									Usage:    "name of the index to delete",
								},
							},
							Action: createActionCommandWithT[deleteCustomIndexArgs](DeleteCustomIndexAction),
						},
						{
							Name:      "list",
							Usage:     "list indexes for a data collection",
							UsageText: createUsageText("data index list", []string{generalFlagOrgID, dataFlagCollectionType}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  generalFlagOrgID,
									Usage: "org ID of the data collection",
								},
								&cli.StringFlag{
									Name:     dataFlagCollectionType,
									Required: true,
									Usage:    formatAcceptedValues("collection type", hotStorageDataSourceType, pipelineSinkDataSourceType),
								},
								&cli.StringFlag{
									Name:  dataFlagPipelineName,
									Usage: "pipeline name (required when --collection-type is 'pipeline-sink')",
								},
							},
							Action: createActionCommandWithT[listCustomIndexesArgs](ListCustomIndexesAction),
						},
					},
				},
			},
		},
		{
			Name:            "dataset",
			Usage:           "work with datasets",
			UsageText:       createUsageText("dataset", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "create",
					Usage:     "create a new dataset",
					UsageText: createUsageText("dataset create", []string{generalFlagOrgID, datasetFlagName}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "org ID for which dataset will be created",
						},
						&cli.StringFlag{
							Name:     datasetFlagName,
							Required: true,
							Usage:    "name of the new dataset",
						},
						&cli.StringFlag{
							Name:  generalFlagType,
							Usage: formatAcceptedValues("type of data the dataset holds", datasetTypeBinary, datasetTypeSequence),
							Value: datasetTypeBinary,
						},
					},
					Action: createActionCommandWithT[datasetCreateArgs](DatasetCreateAction),
				},
				{
					Name:  "rename",
					Usage: "rename an existing dataset",
					UsageText: createUsageText("dataset rename",
						[]string{datasetFlagDatasetID, datasetFlagName}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     datasetFlagDatasetID,
							Required: true,
							Usage:    "dataset ID of the dataset that will be renamed",
						},
						&cli.StringFlag{
							Name:     datasetFlagName,
							Required: true,
							Usage:    "new name for the dataset",
						},
					},
					Action: createActionCommandWithT[datasetRenameArgs](DatasetRenameAction),
				},
				{
					Name:  "list",
					Usage: "list dataset information from specified IDs or for an org ID",
					UsageText: fmt.Sprintf("viam [global options] dataset list [--%s=<%s> | --%s=<%s>]",
						datasetFlagDatasetIDs, datasetFlagDatasetIDs, generalFlagOrgID, generalFlagOrgID),
					Description: "In order to list datasets, an org ID or a list of dataset IDs is required",
					Flags: []cli.Flag{
						&cli.StringSliceFlag{
							Name:  datasetFlagDatasetIDs,
							Usage: fmt.Sprintf("dataset IDs of datasets to be listed, required if '%s' is not given", generalFlagOrgID),
						},
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: fmt.Sprintf("org ID for which datasets will be listed, required if '%s' is not given", datasetFlagDatasetIDs),
						},
					},
					Action: createActionCommandWithT[datasetListArgs](DatasetListAction),
				},
				{
					Name:      "delete",
					Usage:     "delete a dataset",
					UsageText: createUsageText("dataset delete", []string{datasetFlagDatasetID}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     datasetFlagDatasetID,
							Required: true,
							Usage:    "ID of the dataset to be deleted",
						},
					},
					Action: createActionCommandWithT[datasetDeleteArgs](DatasetDeleteAction),
				},
				{
					Name:  "export",
					Usage: "download data from a dataset (binary datasets: image + JSONL files; sequence datasets: Parquet zip)",
					UsageText: createUsageText("dataset export",
						[]string{generalFlagDestination, datasetFlagDatasetID}, true, false),
					Description: "For binary datasets, downloads images and a dataset.jsonl manifest into the destination. " +
						"For sequence datasets, kicks off an async Parquet export on the server, polls until ready, " +
						"writes <dataset-id>.zip into the destination, and (unless --only-parquet is set) downloads " +
						"each referenced binary blob to <destination>/binary_data/<binary_data_id><file_ext>. " +
						"The --only-jsonl and --force-linux-path flags apply only to the binary flow; --poll-interval, " +
						"--max-wait, and --only-parquet apply only to the sequence flow; --parallel and --timeout " +
						"apply to both.",
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      generalFlagDestination,
							Required:  true,
							Usage:     "output directory for downloaded data",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:     datasetFlagDatasetID,
							Required: true,
							Usage:    "dataset ID of the dataset to be downloaded",
						},
						&cli.BoolFlag{
							Name:  datasetFlagOnlyJSONLines,
							Usage: "option to include only the JSON Lines files for local testing; no binary data will be downloaded",
						},
						&cli.UintFlag{
							Name:      dataFlagParallelDownloads,
							Usage:     "number of download requests to make in parallel",
							Value:     defaultParallelBinaryDownloads,
							Validator: mustBePositiveUint(dataFlagParallelDownloads),
						},
						&cli.UintFlag{
							Name:  dataFlagTimeout,
							Usage: "number of seconds to wait for large file downloads",
							Value: 30,
						},
						&cli.BoolFlag{
							Name:  datasetFlagForceLinuxPath,
							Usage: "force the use of Linux-style paths for the dataset.jsonl file",
						},
						&cli.DurationFlag{
							Name:  datasetFlagPollInterval,
							Usage: "for sequence datasets: how often to poll the export job (default 5s)",
							Value: 5 * time.Second,
						},
						&cli.DurationFlag{
							Name:  datasetFlagMaxWait,
							Usage: "for sequence datasets: max time to wait for the export to complete (default 30m)",
							Value: 30 * time.Minute,
						},
						&cli.BoolFlag{
							Name:  datasetFlagOnlyParquet,
							Usage: "for sequence datasets: skip downloading the referenced binary blobs (only the parquet zip is written)",
						},
					},
					Action: createActionCommandWithT[datasetDownloadArgs](DatasetDownloadAction),
				},
				{
					Name:      "merge",
					Usage:     "merge multiple datasets into a new dataset",
					UsageText: createUsageText("dataset merge", []string{generalFlagOrgID, datasetFlagName, datasetFlagDatasetIDs}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID where the merged dataset will be created",
						},
						&cli.StringFlag{
							Name:     datasetFlagName,
							Required: true,
							Usage:    "name of the new merged dataset",
						},
						&cli.StringSliceFlag{
							Name:     datasetFlagDatasetIDs,
							Required: true,
							Usage:    "dataset IDs to merge (comma-separated list)",
						},
					},
					Action: createActionCommandWithT[datasetMergeArgs](DatasetMergeAction),
				},
				{
					Name:            "data",
					Usage:           "add or remove data from datasets",
					UsageText:       createUsageText("dataset data", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						//nolint:dupl
						{
							Name:            "add",
							Usage:           "adds binary data either by IDs or filter to dataset",
							UsageText:       createUsageText("dataset data add", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:  "ids",
									Usage: "adds binary data with binary data ids in a single org and location to dataset",
									UsageText: createUsageText(
										"dataset data add ids", []string{datasetFlagDatasetID, dataFlagBinaryDataIDs}, false, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID to which data will be added",
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:     dataFlagBinaryDataIDs,
											Usage:    "binary data IDs of data belonging to specified org and location",
											Required: true,
										},
									},
									Action: createActionCommandWithT[dataAddToDatasetByIDsArgs](DataAddToDatasetByIDs),
								},
								{
									Name:      "filter",
									Usage:     "adds binary data associated with a filter to a dataset",
									UsageText: createUsageText("dataset data add filter", []string{datasetFlagDatasetID}, true, false),
									Flags: append([]cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID to which data will be added",
											Required: true,
										},
										&cli.StringSliceFlag{
											Name: generalFlagTags,
											Usage: "tags filter. " +
												"accepts 'tagged' for all tagged data, 'untagged' for all untagged data, " +
												"or a list of tags for all data matching any of the tags",
										},
									},
										commonFilterFlags...),
									Action: createActionCommandWithT[dataAddToDatasetByFilterArgs](DataAddToDatasetByFilter),
								},
							},
						},
						//nolint:dupl
						{
							Name:            "remove",
							Usage:           "removes binary data either by IDs or filter from dataset",
							UsageText:       createUsageText("dataset data remove", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:  "ids",
									Usage: "removes binary data with binary data ids in a single org and location from a dataset",
									UsageText: createUsageText(
										"dataset data remove ids", []string{datasetFlagDatasetID, dataFlagBinaryDataIDs}, false, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID from which data will be removed",
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:     dataFlagBinaryDataIDs,
											Usage:    "binary data IDs of data belonging to specified org and location",
											Required: true,
										},
									},
									Action: createActionCommandWithT[dataRemoveFromDatasetArgs](DataRemoveFromDataset),
								},
								{
									Name:      "filter",
									Usage:     "removes binary data associated with a filter from a dataset",
									UsageText: createUsageText("dataset data remove filter", []string{datasetFlagDatasetID}, true, false),
									Flags: append([]cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID from which data will be removed",
											Required: true,
										},
										&cli.StringSliceFlag{
											Name: generalFlagTags,
											Usage: "tags filter. " +
												"accepts 'tagged' for all tagged data, 'untagged' for all untagged data, " +
												"or a list of tags for all data matching any of the tags",
										},
									},
										commonFilterFlags...),
									Action: createActionCommandWithT[dataRemoveFromDatasetByFilterArgs](DataRemoveFromDatasetByFilter),
								},
							},
						},
					},
				},
				{
					Name:            "sequence",
					Usage:           "add or remove sequences from a sequence dataset",
					UsageText:       createUsageText("dataset sequence", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:  "add",
							Usage: "adds sequences to a sequence dataset",
							UsageText: createUsageText("dataset sequence add",
								[]string{datasetFlagDatasetID, sequenceFlagSequenceIDs}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     datasetFlagDatasetID,
									Required: true,
									Usage:    "ID of the sequence dataset to which sequences will be added",
								},
								&cli.StringSliceFlag{
									Name:     sequenceFlagSequenceIDs,
									Required: true,
									Usage:    "IDs of the sequences to add",
								},
							},
							Action: createActionCommandWithT[datasetSequenceArgs](DatasetSequenceAddAction),
						},
						{
							Name:  "remove",
							Usage: "removes sequences from a sequence dataset",
							UsageText: createUsageText("dataset sequence remove",
								[]string{datasetFlagDatasetID, sequenceFlagSequenceIDs}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     datasetFlagDatasetID,
									Required: true,
									Usage:    "ID of the sequence dataset from which sequences will be removed",
								},
								&cli.StringSliceFlag{
									Name:     sequenceFlagSequenceIDs,
									Required: true,
									Usage:    "IDs of the sequences to remove",
								},
							},
							Action: createActionCommandWithT[datasetSequenceArgs](DatasetSequenceRemoveAction),
						},
					},
				},
			},
		},
		{
			Name:            "datapipelines",
			Usage:           "manage and track data pipelines",
			UsageText:       createUsageText("datapipelines", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:  "list",
					Usage: "list data pipelines for an organization ID",
					UsageText: createUsageText("datapipelines list",
						[]string{generalFlagOrgID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID for which data pipelines will be listed",
						},
					},
					Action: createActionCommandWithT[datapipelineListArgs](DatapipelineListAction),
				},
				{
					Name:      "describe",
					Usage:     "describe a data pipeline and its status",
					UsageText: createUsageText("datapipelines describe", []string{generalFlagID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagID,
							Usage:    "ID of the data pipeline to describe",
							Required: true,
						},
					},
					Action: createActionCommandWithT[datapipelineDescribeArgs](DatapipelineDescribeAction),
				},
				{
					Name:  "create",
					Usage: "create a new data pipeline",
					UsageText: createUsageText("datapipelines create",
						[]string{generalFlagOrgID, generalFlagName, datapipelineFlagSchedule, datapipelineFlagEnableBackfill}, false, false,
						fmt.Sprintf("[--%s=<%s> | --%s=<%s>]",
							dataFlagMQL, dataFlagMQL,
							dataFlagMQLFile, dataFlagMQLFile),
					),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID for which data pipeline will be created",
						},
						&cli.StringFlag{
							Name:     generalFlagName,
							Usage:    "name of the new data pipeline",
							Required: true,
						},
						&cli.StringFlag{
							Name:     datapipelineFlagSchedule,
							Usage:    "schedule of the new data pipeline (cron expression)",
							Required: true,
						},
						&cli.StringFlag{
							Name:  dataFlagMQL,
							Usage: "MQL query for the new data pipeline",
						},
						&cli.StringFlag{
							Name:  dataFlagMQLFile,
							Usage: "path to JSON file containing MQL query for the new data pipeline",
						},
						&cli.BoolFlag{
							Name:     datapipelineFlagEnableBackfill,
							Usage:    "enable data pipeline to run over organization's historical data",
							Required: true,
						},
						&cli.StringFlag{
							Name:  dataFlagDataSourceType,
							Usage: formatAcceptedValues("data source type for the new data pipeline", pipelineDataSourceTypes...),
						},
					},
					Action: createActionCommandWithT[datapipelineCreateArgs](DatapipelineCreateAction),
				},
				{
					Name:      "rename",
					Usage:     "rename a data pipeline",
					UsageText: createUsageText("datapipelines rename", []string{generalFlagID, generalFlagName}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagID,
							Usage:    "ID of the data pipeline to rename",
							Required: true,
						},
						&cli.StringFlag{
							Name:     generalFlagName,
							Usage:    "new name for the data pipeline",
							Required: true,
						},
					},
					Action: createActionCommandWithT[datapipelineRenameArgs](DatapipelineRenameAction),
				},
				{
					Name:      "delete",
					Usage:     "delete a data pipeline",
					UsageText: createUsageText("datapipelines delete", []string{generalFlagID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagID,
							Usage:    "ID of the data pipeline to delete",
							Required: true,
						},
					},
					Action: createActionCommandWithT[datapipelineDeleteArgs](DatapipelineDeleteAction),
				},
				{
					Name:      "enable",
					Usage:     "enable a data pipeline",
					UsageText: createUsageText("datapipelines enable", []string{generalFlagID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagID,
							Usage:    "ID of the data pipeline to enable",
							Required: true,
						},
					},
					Action: createActionCommandWithT[datapipelineEnableArgs](DatapipelineEnableAction),
				},
				{
					Name:      "disable",
					Usage:     "disable a data pipeline",
					UsageText: createUsageText("datapipelines disable", []string{generalFlagID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagID,
							Usage:    "ID of the data pipeline to disable",
							Required: true,
						},
					},
					Action: createActionCommandWithT[datapipelineDisableArgs](DatapipelineDisableAction),
				},
			},
		},
		{
			Name:            "train",
			Usage:           "train on data",
			UsageText:       createUsageText("train", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "containers",
					Usage:     "returns container information for custom training",
					UsageText: createUsageText("train containers", nil, false, false),
					Commands: []*cli.Command{
						{
							Name:      "list",
							Usage:     "lists supported containers for custom training",
							UsageText: createUsageText("train containers list", nil, false, false),
							Flags: []cli.Flag{
								&cli.BoolFlag{
									Name:  mlTrainingFlagIncludeURIs,
									Usage: "show container URIs with the list of containers",
								},
								&cli.StringFlag{
									Name:     generalFlagOrgID,
									Aliases:  []string{generalFlagAliasOrg, generalFlagOrganization},
									Usage:    "the org ID for which to list available containers for custom training jobs",
									Required: false,
								},
							},
							Action: createActionCommandWithT[mlListContainersArgs](MLListContainers),
						},
						{
							Name:      "register",
							Usage:     "registers a custom container for custom training",
							UsageText: createUsageText("train containers register", []string{mlRegisterContainersImageURI}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:        generalFlagOrgID,
									Usage:       "organization ID that will own the container",
									DefaultText: "the default org set with `viam defaults set-org`",
								},
								&cli.StringFlag{
									Name:     mlRegisterContainersImageURI,
									Usage:    "docker image URI of the container",
									Required: true,
								},
								&cli.StringFlag{
									Name:     mlTrainingFlagDescription,
									Usage:    "acts as the container display name",
									Required: true,
								},
							},
							Action: createActionCommandWithT[registerContainersArgs](RegisterContainer),
						},
						{
							Name:      "delete",
							Usage:     "deletes a custom training container",
							UsageText: createUsageText("train containers delete", []string{generalFlagID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagID,
									Usage:    "ID of the custom container to delete, as shown by `train containers list`",
									Required: true,
								},
							},
							Action: createActionCommandWithT[mlDeleteContainerArgs](MLDeleteContainer),
						},
					},
				},
				{
					Name:      "submit",
					Usage:     "submits training job on data in Viam cloud",
					UsageText: createUsageText("train submit", nil, false, true),
					Commands: []*cli.Command{
						{
							Name:  "managed",
							Usage: "submits training job on data in Viam cloud with a Viam-managed training script",
							UsageText: createUsageText("train submit managed",
								[]string{datasetFlagDatasetID, trainFlagModelOrgID, generalFlagModelName, trainFlagModelType, trainFlagModelLabels},
								true, false,
							),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     datasetFlagDatasetID,
									Usage:    "dataset ID",
									Required: true,
								},
								&cli.StringFlag{
									Name:     trainFlagModelOrgID,
									Usage:    "org ID to train and save ML model in",
									Required: true,
								},
								&cli.StringFlag{
									Name:     generalFlagModelName,
									Usage:    "name of ML model",
									Required: true,
								},
								&cli.StringFlag{
									Name: trainFlagModelType,
									Usage: formatAcceptedValues(
										"type of model to train",
										"single_label_classification", "multi_label_classification", "object_detection",
									),
									Required: true,
								},
								&cli.StringFlag{
									Name: trainFlagModelFramework,
									Usage: formatAcceptedValues(
										"framework of model to train",
										"tflite", "tensorflow",
									),
									Required: true,
								},
								&cli.StringSliceFlag{
									Name:     trainFlagModelLabels,
									Usage:    "labels to train on. these will either be classification or object detection labels",
									Required: true,
								},
								&cli.StringFlag{
									Name:        trainFlagModelVersion,
									Usage:       "version of ML model",
									DefaultText: "current timestamp",
								},
							},
							Action: createActionCommandWithT[mlSubmitTrainingJobArgs](MLSubmitTrainingJob),
						},
						{
							Name:            "custom",
							Usage:           "submits custom training job on data in Viam cloud",
							UsageText:       createUsageText("train submit custom", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:  "from-registry",
									Usage: "submits custom training job with an existing training script in the registry on data in Viam cloud",
									UsageText: createUsageText("train submit custom from-registry",
										[]string{
											datasetFlagDatasetID, generalFlagOrgID,
											generalFlagModelName, mlTrainingFlagName,
											generalFlagVersion, mlTrainingFlagContainerID,
										},
										true, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID",
											Required: true,
										},
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "org ID to train and save ML model in",
										},
										&cli.StringFlag{
											Name:     generalFlagModelName,
											Usage:    "name of ML model",
											Required: true,
										},
										&cli.StringFlag{
											Name:  trainFlagModelVersion,
											Usage: "version of ML model. defaults to current timestamp if unspecified.",
										},
										&cli.StringFlag{
											Name: mlTrainingFlagName,
											Usage: "registry name of the ML training script to use for training, " +
												"should be formatted as prefix:itemname where prefix is either the org ID or the namespace.",
											Required: true,
										},
										&cli.StringFlag{
											Name:     generalFlagVersion,
											Usage:    "version of the ML training script to use for training.",
											Required: true,
										},
										&cli.StringFlag{
											Name:     mlTrainingFlagContainerID,
											Usage:    `ID of the training container to use; must be a supported container for this org.`,
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:  generalFlagArgs,
											Usage: "command line arguments to run the training script with. should be formatted as option1=value1,option2=value2",
										},
									},
									Action: createActionCommandWithT[mlSubmitCustomTrainingJobArgs](MLSubmitCustomTrainingJob),
								},
								{
									Name:  "with-upload",
									Usage: "submits custom training job with an upload training script on data in Viam cloud",
									UsageText: createUsageText("train submit custom with-upload",
										[]string{
											generalFlagOrgID, datasetFlagDatasetID,
											trainFlagModelOrgID, generalFlagModelName, generalFlagPath,
											mlTrainingFlagName, mlTrainingFlagContainerID,
										},
										true, false,
									),
									Flags: []cli.Flag{
										&cli.StringFlag{
											Name:     datasetFlagDatasetID,
											Usage:    "dataset ID",
											Required: true,
										},
										&cli.StringFlag{
											Name:     generalFlagModelName,
											Usage:    "name of ML model",
											Required: true,
										},
										&cli.StringFlag{
											Name:  trainFlagModelVersion,
											Usage: "version of ML model. defaults to current timestamp if unspecified.",
										},
										&cli.StringFlag{
											Name:  mlTrainingFlagURL,
											Usage: "url of Github repository associated with the training scripts",
										},
										&cli.StringFlag{
											Name:      generalFlagPath,
											Usage:     "path to ML training scripts for upload",
											Required:  true,
											TakesFile: true,
										},
										&cli.StringFlag{
											Name:  generalFlagOrgID,
											Usage: "org ID to save the custom training script in",
										},
										&cli.StringFlag{
											Name:     trainFlagModelOrgID,
											Required: true,
											Usage:    "org ID to upload and run training job",
										},
										&cli.StringFlag{
											Name:     mlTrainingFlagName,
											Usage:    "script name of the ML training script to upload",
											Required: true,
										},
										&cli.StringFlag{
											Name:        generalFlagVersion,
											Usage:       "version of the ML training script to upload",
											DefaultText: "current timestamp",
										},
										&cli.StringFlag{
											Name:     mlTrainingFlagFramework,
											Usage:    formatAcceptedValues("framework of the ML training script to upload", modelFrameworks...),
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:  mlTrainingFlagModuleResource,
											Usage: "module resource to deploy along with the ML model, as a model triple (namespace:module:model).",
										},
										&cli.StringFlag{
											Name:  trainFlagModelType,
											Usage: formatAcceptedValues("task type of the ML training script to upload", modelTypes...),
										},
										&cli.StringFlag{
											Name:     mlTrainingFlagContainerID,
											Usage:    `ID of the training container to use; must be a supported container for this org.`,
											Required: true,
										},
										&cli.StringSliceFlag{
											Name:  generalFlagArgs,
											Usage: "command line arguments to run the training script with. should be formatted as option1=value1,option2=value2",
										},
									},
									Action: createActionCommandWithT[mlSubmitCustomTrainingJobWithUploadArgs](MLSubmitCustomTrainingJobWithUpload),
								},
							},
						},
					},
				},
				{
					Name:      "get",
					Usage:     "gets training job from Viam cloud based on training job ID",
					UsageText: createUsageText("train get", []string{trainFlagJobID}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     trainFlagJobID,
							Usage:    "training job ID",
							Required: true,
						},
					},
					Action: createActionCommandWithT[dataGetTrainingJobArgs](DataGetTrainingJob),
				},
				{
					Name:      "logs",
					Usage:     "gets training job logs from Viam cloud based on training job ID",
					UsageText: createUsageText("train logs", []string{trainFlagJobID}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     trainFlagJobID,
							Usage:    "training job ID",
							Required: true,
						},
					},
					Action: createActionCommandWithT[mlGetTrainingJobLogsArgs](MLGetTrainingJobLogs),
				},
				{
					Name:      "cancel",
					Usage:     "cancels training job in Viam cloud based on training job ID",
					UsageText: createUsageText("train cancel", []string{trainFlagJobID}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     trainFlagJobID,
							Usage:    "training job ID",
							Required: true,
						},
					},
					Action: createActionCommandWithT[dataCancelTrainingJobArgs](DataCancelTrainingJob),
				},
				{
					Name:      "list",
					Usage:     "list training jobs in Viam cloud based on organization ID",
					UsageText: createUsageText("train list", []string{generalFlagOrgID}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "org ID",
						},
						&cli.StringFlag{
							Name:  trainFlagJobStatus,
							Usage: formatAcceptedValues("training status to filter for", allTrainingStatusValues()...),
							Value: defaultTrainingStatus(),
						},
					},
					Action: createActionCommandWithT[dataListTrainingJobsArgs](DataListTrainingJobs),
				},
			},
		},
		{
			Name:            "machines",
			Aliases:         []string{"machine", "robots", "robot"},
			Usage:           "work with machines",
			UsageText:       createUsageText("machines", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "create",
					Usage:     "create a new machine",
					UsageText: createUsageText("machines create", []string{generalFlagName, generalFlagLocation}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagName,
							Required: true,
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagLocation,
								Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagOrganization,
								Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								Usage:   "disambiguate between identically named locations in different organizations",
							},
						},
					},
					Action: createActionCommandWithT(CreateMachineAction),
				},
				{
					Name:      "delete",
					Usage:     "delete a machine. Passing location and organization is unnecessary but speeds up the process",
					UsageText: createUsageText("machines delete", []string{generalFlagMachine}, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:     generalFlagMachine,
								Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
								Required: true,
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagLocation,
								Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagOrganization,
								Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
							},
						},
					},
					Action: createActionCommandWithT(DeleteMachineAction),
				},
				{
					Name:      "update",
					Usage:     "move a machine from one location to another and/or rename the machine",
					UsageText: createUsageText("machines move", []string{}, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:     generalFlagMachine,
								Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
								Required: true,
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagLocation,
								Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
							},
						},
						&cli.StringFlag{
							Name: generalFlagNewLocation,
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagOrganization,
								Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
							},
						},
						&cli.StringFlag{
							Name: generalFlagNewName,
						},
					},
					Action: createActionCommandWithT(UpdateMachineAction),
				},
				{
					Name:      "list",
					Usage:     "list machines in an organization and location",
					UsageText: createUsageText("machines list", nil, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagOrganization,
								Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								DefaultText: "the default org argument if set, else the first organization alphabetically",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagLocation,
								Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
								DefaultText: "the default location argument if set, else the first location alphabetically",
							},
						},
						&cli.BoolFlag{
							Name:  flagAll,
							Usage: "list all machines in the organization. overrides location flag",
						},
						outputFormatFlag(),
					},
					Action: createActionCommandWithT[listRobotsActionArgs](ListRobotsAction),
				},
				{
					Name:            "api-key",
					Usage:           "work with a machine's api keys",
					UsageText:       createUsageText("machines api-key", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "create",
							Usage:     "create an api-key for your machine",
							UsageText: createUsageText("machines api-key create", []string{generalFlagMachineID}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagMachineID,
										Aliases:  []string{generalFlagAliasRobotID},
										Required: true,
										Usage:    "id of the machine to create an api-key for",
									},
								},
								&cli.StringFlag{
									Name:        generalFlagName,
									Usage:       "the name of the key",
									DefaultText: "login info with the current time",
								},
								&cli.StringFlag{
									Name:        generalFlagOrgID,
									Usage:       "the org-id to attach this api-key to.",
									DefaultText: "default-org value if set, else the org attached to the machine if only one exists",
								},
							},
							Action: createActionCommandWithT[robotAPIKeyCreateArgs](RobotAPIKeyCreateAction),
						},
						{
							Name:      "delete",
							Usage:     "delete an api-key for your machine",
							UsageText: createUsageText("machines api-key delete", []string{generalFlagKeyID}, false, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagKeyID,
									Required: true,
									Usage:    "id of the api-key to delete",
								},
							},
							Action: createActionCommandWithT[apiKeyDeleteArgs](APIKeyDeleteAction),
						},
					},
				},
				{
					Name:      "status",
					Usage:     "display machine status",
					UsageText: createUsageText("machines status", []string{generalFlagMachine}, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:     generalFlagMachine,
								Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
								Required: true,
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagOrganization,
								Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								DefaultText: "default-org value if set, else the first organization alphabetically",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagLocation,
								Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
								DefaultText: "default-location value if set, else the first location alphabetically",
							},
						},
						outputFormatFlag(),
					},
					Action: createActionCommandWithT[robotsStatusArgs](RobotsStatusAction),
				},
				{
					Name:      "logs",
					Aliases:   []string{"log"},
					Usage:     "display machine logs",
					UsageText: createUsageText("machines logs", []string{generalFlagMachine}, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:     generalFlagMachine,
								Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
								Required: true,
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagOrganization,
								Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								DefaultText: "default-org value if set, else the first organization alphabetically",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagLocation,
								Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
								DefaultText: "default-location value if set, else the first location alphabetically",
							},
						},
						&cli.StringFlag{
							Name:  logsFlagOutputFile,
							Usage: "path to output file",
						},
						&cli.StringFlag{
							Name:  generalFlagFormat,
							Usage: "file format (text or json)",
						},
						&cli.StringFlag{
							Name:  logsFlagKeyword,
							Usage: "filter logs by keyword",
						},
						&cli.StringSliceFlag{
							Name:  logsFlagLevels,
							Usage: "filter logs by levels (e.g., info, warn, error)",
						},
						&cli.StringFlag{
							Name:  generalFlagStart,
							Usage: "ISO-8601 timestamp in RFC3339 format indicating the start of the interval filter (e.g., 2025-01-15T14:00:00Z)",
							DefaultText: "24 hours before --" + generalFlagEnd + " when it is set, 24 hours ago otherwise, " +
								"unless --" + logsFlagRange + " is set",
						},
						&cli.StringFlag{
							Name:  generalFlagEnd,
							Usage: "ISO-8601 timestamp in RFC3339 format indicating the end of the interval filter (e.g., 2025-01-15T15:00:00Z)",
						},
						&cli.StringFlag{
							Name: logsFlagRange,
							Usage: "duration string in minutes, hours, or days (e.g. 10m, 10h, 10d) that is resolved against whichever " +
								"of --" + generalFlagStart + " and --" + generalFlagEnd + " is present: with only --" + generalFlagEnd +
								", [end - range, end]; with only --" + generalFlagStart + ", [start, start + range]; with neither, " +
								"[now - range, now]. specifying --" + logsFlagRange + " together with both --" + generalFlagStart +
								" and --" + generalFlagEnd + " is an error",
						},
						&cli.StringFlag{
							Name: logsFlagOrder,
							Usage: formatAcceptedValues(
								"order in which logs are returned, by time: "+logOrderAscending+" is oldest logs first, "+
									logOrderDescending+" is newest logs first",
								logOrderAscending, logOrderDescending,
							),
							DefaultText: logOrderDescending,
						},
						&cli.IntFlag{
							Name:        generalFlagCount,
							Usage:       "maximum number of logs to fetch",
							DefaultText: "all logs in the time range",
						},
					},
					Action: createActionCommandWithT[robotsLogsArgs](RobotsLogsAction),
				},
				{
					Name:            "part",
					Usage:           "work with a machine part",
					UsageText:       createUsageText("machines part", nil, false, true),
					HideHelpCommand: true,
					Commands: []*cli.Command{
						{
							Name:      "create",
							Usage:     "create a machine part",
							UsageText: createUsageText("machines part create", []string{generalFlagPartName, generalFlagMachine}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagPartName,
									Required: true,
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagMachine,
										Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
										Required: true,
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagOrganization,
										Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagLocation,
										Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
									},
								},
							},
							Action: createActionCommandWithT(machinesPartCreateAction),
						},
						{
							Name:      "delete",
							Usage:     "delete a robot part",
							UsageText: createUsageText("machines part delete", []string{generalFlagPart}, true, false),
							Flags:     commonPartFlags,
							Action:    createActionCommandWithT(machinesPartDeleteAction),
						},
						{
							Name:  "add-resource",
							Usage: "add a resource to a machine part",
							UsageText: createUsageText(
								"machines part add-resource", []string{generalFlagPart, generalFlagName, generalFlagModelName}, true, false,
							),
							// TODO (RSDK-13064): reconsider which flags are required when using huh for visual UI
							Flags: append(commonPartFlags, []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagName,
									Required: true,
								},
								&cli.StringFlag{
									Name:     generalFlagModelName,
									Required: true,
								},
								&cli.StringFlag{
									Name:  generalFlagAPI,
									Usage: "resource API triplet (e.g., acme:demo:my-gizmo). Use with custom resource subtypes",
								},
								&cli.StringFlag{
									Name:  generalFlagResourceSubtype,
									Usage: "subtype of resource (e.g., arm). Use with standard resource subtypes",
								},
							}...),
							Action: createActionCommandWithT(robotsPartAddResourceAction),
						},
						{
							Name:      "remove-resource",
							Usage:     "remove a resource from a machine part",
							UsageText: createUsageText("machines part remove-resource", []string{generalFlagPart, generalFlagName}, true, false),
							Flags:     append(commonPartFlags, &cli.StringFlag{Name: generalFlagName, Required: true}),
							Action:    createActionCommandWithT(robotsPartRemoveResourceAction),
						},
						{
							Name:      "status",
							Usage:     "display part status",
							UsageText: createUsageText("machines part status", []string{generalFlagPart}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagPart,
										Aliases:  []string{generalFlagPartID, generalFlagPartName},
										Required: true,
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagOrganization,
										Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
										DefaultText: "default-org value if set, else the first organization alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagLocation,
										Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
										DefaultText: "default-location value if set, else the first location alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachine,
										Aliases: []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
									},
								},
							},
							Action: createActionCommandWithT[robotsPartStatusArgs](RobotsPartStatusAction),
						},
						{
							Name:      "history",
							Usage:     "display configuration history for a machine part",
							UsageText: createUsageText("machines part history", []string{generalFlagPart}, true, false),
							Flags: append(commonPartFlags,
								&cli.StringFlag{
									Name:  "filter-by-email",
									Usage: "show only history entries saved by this email address",
								},
								&cli.StringFlag{
									Name:  generalFlagStart,
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the start of the interval filter (e.g., 2025-01-15T14:00:00Z)",
								},
								&cli.StringFlag{
									Name:  generalFlagEnd,
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the end of the interval filter (e.g., 2025-01-15T15:00:00Z)",
								},
								&cli.IntFlag{
									Name:  generalFlagCount,
									Value: defaultHistoryCount,
									Usage: "maximum number of history entries to list, or 0 for every entry in the range",
								},
							),
							Action: createActionCommandWithT[machinesPartHistoryArgs](machinesPartHistoryAction),
						},
						{
							Name:      "config",
							Usage:     "print a machine part's config JSON to stdout",
							UsageText: createUsageText("machines part config", []string{generalFlagPart}, true, false),
							Flags: append(commonPartFlags,
								&cli.StringFlag{
									Name: generalFlagAt,
									Usage: "ISO-8601 timestamp in RFC3339 format to fetch the config that was in effect at that " +
										"time (e.g., 2025-01-15T14:00:00Z)",
									DefaultText: "current config",
								},
							),
							Action: createActionCommandWithT[machinesPartConfigArgs](machinesPartConfigAction),
						},
						{
							Name:      "logs",
							Aliases:   []string{"log"},
							Usage:     "display part logs",
							UsageText: createUsageText("machines part logs", []string{generalFlagPart}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagPart,
										Aliases:  []string{generalFlagPartID, generalFlagPartName},
										Required: true,
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagOrganization,
										Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
										DefaultText: "default-org value if set, else the first organization alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagLocation,
										Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
										DefaultText: "default-location value if set, else the first location alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachine,
										Aliases: []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
									},
								},
								&cli.BoolFlag{
									Name:  logsFlagErrors,
									Usage: "show only errors",
								},
								&cli.BoolFlag{
									Name:    logsFlagTail,
									Aliases: []string{"f"},
									Usage:   "follow logs",
								},
								&cli.StringFlag{
									Name:        generalFlagStart,
									Usage:       "ISO-8601 timestamp in RFC3339 format indicating the start of the interval filter (e.g., 2025-01-15T14:00:00Z)",
									DefaultText: "24 hours ago",
								},
								&cli.StringFlag{
									Name:  generalFlagEnd,
									Usage: "ISO-8601 timestamp in RFC3339 format indicating the end of the interval filter (e.g., 2025-01-15T15:00:00Z)",
								},
								&cli.IntFlag{
									Name:        generalFlagCount,
									Usage:       "maximum number of logs to fetch",
									DefaultText: "all logs in the time range",
								},
							},
							Action: createActionCommandWithT[robotsPartLogsArgs](RobotsPartLogsAction),
						},
						{
							Name:            "fragments",
							Usage:           "work with fragments on a part",
							UsageText:       createUsageText("machines part fragments", nil, false, true),
							HideHelpCommand: true,
							Commands: []*cli.Command{
								{
									Name:      "add",
									Usage:     "add a fragment to a part",
									UsageText: createUsageText("machines part fragments add", []string{generalFlagPart}, true, false),
									Flags: append(commonPartFlags, &cli.StringFlag{
										Name:  generalFlagFragment,
										Usage: "fragment name or ID to add (if not provided, uses interactive selection)",
									}),
									Action: createActionCommandWithT(RobotsPartAddFragmentAction),
								},
								{
									Name:      "remove",
									Usage:     "remove a fragment from a part",
									UsageText: createUsageText("machines part fragments remove", []string{generalFlagPart}, true, false),
									Flags: append(commonPartFlags, &cli.StringFlag{
										Name:  generalFlagFragment,
										Usage: "fragment name or ID to remove (if not provided, uses interactive selection)",
									}),
									Action: createActionCommandWithT(RobotsPartRemoveFragmentAction),
								},
							},
						},
						{
							Name:      "restart",
							Usage:     "request part restart",
							UsageText: createUsageText("machines part restart", []string{generalFlagPart}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagPart,
										Aliases:  []string{generalFlagPartID, generalFlagPartName},
										Required: true,
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagOrganization,
										Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
										DefaultText: "default-org value if set, else the first organization alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:        generalFlagLocation,
										Aliases:     []string{generalFlagLocationID, generalFlagAliasLocationName},
										DefaultText: "default-location value if set, else the first location alphabetically",
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachine,
										Aliases: []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
									},
								},
							},
							Action: createActionCommandWithT[robotsPartRestartArgs](RobotsPartRestartAction),
						},
						{
							Name:      "run",
							Usage:     "run a command on a machine part",
							UsageText: createUsageText("machines part run", []string{generalFlagPart, generalFlagMethod}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagPart,
										Aliases:  []string{generalFlagPartID, generalFlagPartName},
										Required: true,
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagOrganization,
										Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagLocation,
										Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
									},
								},
								&AliasStringFlag{
									cli.StringFlag{
										Name:    generalFlagMachine,
										Aliases: []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
									},
								},
								&cli.StringFlag{
									Name:    runFlagData,
									Aliases: []string{"d"},
								},
								&cli.DurationFlag{
									Name:    runFlagStream,
									Aliases: []string{"s"},
								},
								&cli.StringFlag{
									Name:     generalFlagMethod,
									Usage:    "method name (e.g., 'DoCommand') or full service method (e.g., 'viam.component.camera.v1.CameraService.DoCommand')",
									Required: false, // should be required but set as false to ensure backwards capability
								},
								&cli.StringFlag{
									Name:    runFlagComponent,
									Aliases: []string{"c"},
									Usage:   "component name - automatically sets 'name' in data and resolves short method names",
								},
							},
							Action: createActionCommandWithT[machinesPartRunArgs](MachinesPartRunAction),
						},
						{
							Name:  "add-job",
							Usage: "add a scheduled job to a machine part",
							Description: `Add a scheduled job that runs a method on a resource at a given interval.
This can be run without any arguments which will launch an interactive builder to help create a job, or with --config:

With --config, pass a single JSON object (inline JSON or path to a JSON file) with:
  name       (required)  unique name for this job
  schedule   (required)  must be one of:
                           "continuous"    run in a loop without stopping
                           a Go duration   e.g. "5s", "1h30m", "500ms"
                           a cron expr     e.g. "0 0 * * *" (5-field) or "*/5 * * * * *" (6-field with seconds)
  resource   (required)  name of the component or service to run the method on
  method     (required)  gRPC method name, e.g. "DoCommand", "GetReadings"
  command    (optional)  JSON object passed as the argument to DoCommand
  log_configuration (optional)  e.g. {"level":"debug"}. Level must be one of: debug, info, warn, error

Example (interactive prompt):
  viam machines part add-job --part=<part-id>

Example with inline JSON:
  viam machines part add-job --part=<part-id> \
    --config '{"name":"my-job","schedule":"1h","resource":"my-sensor","method":"GetReadings"}'

Example with a JSON file:
  viam machines part add-job --part=<part-id> --config ./job.json`,
							UsageText: createUsageText("machines part add-job", []string{generalFlagPart, generalFlagConfig}, true, false),
							Flags: append(commonPartFlags, &cli.StringFlag{
								Name:     generalFlagConfig,
								Required: false,
								Usage:    "JSON job config or path to JSON file; omit to use the interactive form",
							}),
							Action: createActionCommandWithT[machinesPartAddJobArgs](machinesPartAddJobAction),
						},
						{
							Name:  "update-job",
							Usage: "update a scheduled job on a machine part",
							Description: `Update an existing job's configuration by name. The --config flag accepts a single JSON
object (inline or a path to a JSON file) with the fields to change. Only the fields provided will
be updated; all other fields remain unchanged. The job name cannot be changed.

Example changing the schedule:
  viam machines part update-job --part=<part-id> --name=my-job --config '{"schedule":"30m"}'

Example changing multiple fields:
  viam machines part update-job --part=<part-id> --name=my-job \
    --config '{"schedule":"0 0 * * *","method":"DoCommand","command":{"action":"reset"}}'`,
							UsageText: createUsageText(
								"machines part update-job",
								[]string{generalFlagPart, generalFlagName, generalFlagConfig}, true, false,
							),
							Flags: append(commonPartFlags, []cli.Flag{
								&cli.StringFlag{
									Name:     generalFlagName,
									Required: true,
									Usage:    "name of the job to update",
								},
								&cli.StringFlag{
									Name:     generalFlagConfig,
									Required: true,
									Usage:    "JSON job config or path to JSON file with fields to update",
								},
							}...),
							Action: createActionCommandWithT[machinesPartUpdateJobArgs](machinesPartUpdateJobAction),
						},
						{
							Name:  "delete-job",
							Usage: "delete a scheduled job from a machine part",
							Description: `Delete an existing job by name.

Example:
  viam machines part delete-job --part=<part-id> --name=my-job`,
							UsageText: createUsageText("machines part delete-job", []string{generalFlagPart, generalFlagName}, true, false),
							Flags: append(commonPartFlags, &cli.StringFlag{
								Name:     generalFlagName,
								Required: true,
								Usage:    "name of the job to delete",
							}),
							Action: createActionCommandWithT[machinesPartDeleteJobArgs](machinesPartDeleteJobAction),
						},
						{
							Name:  "shell",
							Usage: "start a shell on a machine part",
							Description: `
In order to use the shell command, the machine must have a valid shell type service.
Organization and location are required flags if the machine/part name are not unique across your account.
`,
							UsageText: createUsageText("machines part shell", []string{generalFlagPart}, false, false),
							Flags:     commonPartFlags,
							Action:    createActionCommandWithT[robotsPartShellArgs](RobotsPartShellAction),
						},
						{
							Name:      "list",
							Usage:     "list parts on a machine",
							UsageText: createUsageText("machines part list", []string{generalFlagMachine}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     generalFlagMachine,
										Aliases:  []string{generalFlagAliasRobot, generalFlagMachineID, generalFlagMachineName},
										Required: true,
									},
								},
								&cli.StringFlag{
									Name:    generalFlagOrganization,
									Aliases: []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								},
								&cli.StringFlag{
									Name:    generalFlagLocation,
									Aliases: []string{generalFlagLocationID, generalFlagAliasLocationName},
								},
								outputFormatFlag(),
							},
							Action: createActionCommandWithT[machinesPartListArgs](MachinesPartListAction),
						},
						{
							Name:  "cp",
							Usage: "copy files to and from a machine part",
							Description: `
In order to use the cp command, the machine must have a valid shell type service. When specifying
the paths to copy to and from, use the 'machine:' prefix to clarify which path is on the machine
(as opposet to local). Specifying ~ or a blank destination for the machine will use the home
directory of the user that is running the process (this may sometimes be root). Organization and
location are required flags if using name (rather than ID) for the part.
Note: There is no progress meter while copying is in progress.

Copy a single file to the machine with a new name:
'viam machine part cp --organization "org" --location "location" --machine "m1" --part "m1-main" my_file machine:/home/user/my-new-file'

Recursively copy a directory to the machine with the same name:
'viam machine part cp --part "m1-main" -r my_dir machine:/home/user/'

Copy multiple files to the machine with recursion and keep original permissions and metadata:
'viam machine part cp --part "m1-main" -r -p my_dir my_file machine:/home/user/some/existing/dir/'

Copy a single file from the machine to a local destination with the same name:
'viam machine part cp --part "m1-main" machine:my_file ~/Downloads/'

Recursively copy a directory from the machine to a local destination with the same name:
'viam machine part cp --part "m1-main" -r machine:my_dir ~/Downloads/'

Copy multiple files from the machine to a local destination with recursion and keep original permissions and metadata:
'viam machine part cp --part "m1-main" -r -p machine:my_dir machine:my_file ~/some/existing/dir/'
`,
							UsageText: createUsageText(
								"machines part cp",
								[]string{generalFlagPart},
								true, false,
								"<source i.e. [machine:]files>... <target i.e. [machine:]files>",
							),
							Flags: append(commonPartFlags, []cli.Flag{
								&cli.BoolFlag{
									Name:    cpFlagRecursive,
									Aliases: []string{"r"},
									Usage:   "recursively copy files",
								},
								&cli.BoolFlag{
									Name:    cpFlagPreserve,
									Aliases: []string{"p"},
									// Note(erd): maybe support access time in the future if needed
									Usage: "preserve modification times and file mode bits from the source files",
								},
								&cli.BoolFlag{
									Name:    generalFlagNoProgress,
									Aliases: []string{"n"},
									Usage:   "hide progress of the file transfer",
								},
							}...),
							Action: createActionCommandWithT[machinesPartCopyFilesArgs](MachinesPartCopyFilesAction),
						},
						{
							Name:  "get-ftdc",
							Usage: "download FTDC data from a machine part",
							Description: `
In order to use the get-ftdc command, the machine must have a valid shell type service.
Organization and location are required flags if using name (rather than ID) for the part.
If [target] is not specified then the FTDC data will be saved to the current working directory.
Note: There is no progress meter while copying is in progress.
`,
							UsageText: createUsageText(
								"machines part get-ftdc",
								[]string{generalFlagPart},
								true, false,
								"[target]",
							),
							Flags: lo.Flatten([][]cli.Flag{
								commonPartFlags,
								commonPathFlags,
							}),
							Action: createActionCommandWithT(MachinesPartGetFTDCAction),
						},
						{
							Name:  "tunnel",
							Usage: "tunnel connections to the specified port on a machine part",
							Description: `Tunnel connections from a local port to a destination port on a machine part.

By default the tunnel resolves the machine and authenticates through app.viam.com. To tunnel
directly (useful in situations with unreliable internet), provide all three of --` + generalFlagAddress + `, --` + generalFlagKeyID + `,
and --` + loginFlagKey + `.`,
							UsageText: createUsageText("machines part tunnel", []string{
								generalFlagPart, tunnelFlagLocalPort, tunnelFlagDestinationPort,
							}, true, false),
							Flags: append(commonPartFlags, []cli.Flag{
								&cli.IntFlag{
									Name:     tunnelFlagLocalPort,
									Required: true,
								},
								&cli.IntFlag{
									Name:     tunnelFlagDestinationPort,
									Required: true,
								},
								&cli.StringFlag{
									Name:  generalFlagAddress,
									Usage: "machine FQDN to dial directly,  (requires --" + generalFlagKeyID + "/--" + loginFlagKey + ")",
								},
								&cli.StringFlag{
									Name:  generalFlagKeyID,
									Usage: "id of the machine api-key to authenticate directly (requires --" + generalFlagAddress + ")",
								},
								&cli.StringFlag{
									Name:  loginFlagKey,
									Usage: "value of the machine api-key to authenticate directly (requires --" + generalFlagAddress + ")",
								},
							}...),
							Action: createActionCommandWithT[robotsPartTunnelArgs](RobotsPartTunnelAction),
						},
						{
							Name:    "visualize",
							Aliases: []string{"viz"},
							Usage:   "open the Viam Visualizer desktop app connected to a machine part",
							Description: `
Resolves the part, writes a launch file with your CLI credentials, and starts the installed
Viam Visualizer. The app is found through --app-path, then VIAM_VISUALIZER_PATH, then the CLI's own
cache in ~/.viam/visualizer, which is filled from the latest GitHub release on first use. Ctrl+C
closes it.
`,
							UsageText: createUsageText("machines part visualize", []string{generalFlagPart}, true, false),
							Flags: append(commonPartFlags, []cli.Flag{
								&cli.StringFlag{
									Name:  visualizeFlagAppPath,
									Usage: "path to the Viam Visualizer app bundle or binary (overrides VIAM_VISUALIZER_PATH)",
								},
								&cli.StringFlag{
									Name:  visualizeFlagAppVersion,
									Usage: "Viam Visualizer release to install and launch (e.g. 2.8.2); default is the latest",
								},
								&cli.BoolFlag{
									Name:  visualizeFlagUpdate,
									Usage: "check for a newer Viam Visualizer release and install it before launching",
								},
							}...),
							Action: createActionCommandWithT[visualizeArgs](machinesPartVisualizeAction),
						},
						{
							Name: "motion",
							Commands: []*cli.Command{
								{
									Name:   "print-config",
									Flags:  commonPartFlags,
									Action: createActionCommandWithT[motionPrintArgs](motionPrintConfigAction),
								},
								{
									Name:   "print-status",
									Flags:  commonPartFlags,
									Action: createActionCommandWithT[motionPrintArgs](motionPrintStatusAction),
								},

								{
									Name: "get-pose",
									Flags: append(commonPartFlags, []cli.Flag{
										&cli.StringFlag{
											Name:     "component",
											Required: true,
										},
									}...),
									Action: createActionCommandWithT[motionGetPoseArgs](motionGetPoseAction),
								},
								{
									Name: "set-pose",
									Flags: append(commonPartFlags, []cli.Flag{
										&cli.StringFlag{
											Name:     "component",
											Required: true,
										},
										&cli.Float64SliceFlag{Name: "x"},
										&cli.Float64SliceFlag{Name: "y"},
										&cli.Float64SliceFlag{Name: "z"},
										&cli.Float64SliceFlag{Name: "ox"},
										&cli.Float64SliceFlag{Name: "oy"},
										&cli.Float64SliceFlag{Name: "oz"},
										&cli.Float64SliceFlag{Name: "theta"},
									}...),
									Action: createActionCommandWithT[motionSetPoseArgs](motionSetPoseAction),
								},
							},
						},
						{
							Name:  "add-trigger",
							Usage: "add a trigger to a machine part",
							UsageText: createUsageText(
								"machines part add-trigger", []string{generalFlagPart, generalFlagConfig}, true, false,
							),
							Description: `Add a trigger to a machine part. Run without --config to use an interactive form,
or provide --config with inline JSON or a path to a JSON file.

Example trigger for part_online (liveness):
  {
    "name": "my-online-trigger",
    "event": {"type": "part_online"},
    "notifications": [{"type": "email", "value": "user@example.com", "seconds_between_notifications": 60}]
  }

Example trigger for part_data_ingested:
  {
    "name": "my-data-trigger",
    "event": {"type": "part_data_ingested", "data_ingested": {"data_types": ["binary"]}},
    "notifications": [{"type": "webhook", "value": "https://example.com/hook", "seconds_between_notifications": 0}]
  }

Example trigger for conditional_data_ingested (data_capture_method format is subtype:name:method):
  {
    "name": "my-conditional-trigger",
    "event": {
      "type": "conditional_data_ingested",
      "conditional": {
        "data_capture_method": "sensor:my-sensor:Readings",
        "condition": {
          "evals": [{"operator": "gt", "value": {"readings": {"cpu": 80}}}]
        }
      }
    },
    "notifications": [{"type": "email", "value": "user@example.com", "seconds_between_notifications": 10}]
  }

Example trigger for conditional_logs_ingested:
  {
    "name": "my-log-trigger",
    "event": {"type": "conditional_logs_ingested", "log_levels": ["error", "warn"]},
    "notifications": [{"type": "email", "value": "all_machine_owners"}]
  }`,
							Flags: append(commonPartFlags, &cli.StringFlag{
								Name:  generalFlagConfig,
								Usage: "JSON trigger config or path to JSON file (omit to use interactive form)",
							}),
							Action: createActionCommandWithT[machinesPartAddTriggerArgs](machinesPartAddTriggerAction),
						},
						{
							Name:      "delete-trigger",
							Usage:     "delete a trigger from a machine part",
							UsageText: createUsageText("machines part delete-trigger", []string{generalFlagPart, generalFlagName}, true, false),
							Flags:     append(commonPartFlags, &cli.StringFlag{Name: generalFlagName, Required: false}),
							Action:    createActionCommandWithT[machinesPartDeleteTriggerArgs](machinesPartDeleteTriggerAction),
						},
					},
				},
			},
		},
		{
			Name:            "fragment",
			Aliases:         []string{"fragments"},
			Usage:           "work with fragments",
			UsageText:       createUsageText("fragment", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "list",
					Usage:     "list fragments for an organization",
					UsageText: createUsageText("fragment list", nil, true, false),
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:        generalFlagOrganization,
								Aliases:     []string{generalFlagAliasOrg, generalFlagOrgID, generalFlagAliasOrgName},
								DefaultText: "default-org value if set, else the first organization alphabetically",
							},
						},
					},
					Action: createActionCommandWithT[fragmentListArgs](fragmentListAction),
				},
				{
					Name:      "get",
					Usage:     "print a fragment's config JSON to stdout",
					UsageText: createUsageText("fragment get", []string{generalFlagFragment}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagFragment,
							Required: true,
							Usage:    "fragment ID to fetch",
						},
						&cli.StringFlag{
							Name:        generalFlagVersion,
							Usage:       "fragment revision or tag to fetch",
							DefaultText: "latest",
						},
					},
					Action: createActionCommandWithT[fragmentGetArgs](fragmentGetAction),
				},
				{
					Name:      "history",
					Usage:     "display revision history for a fragment",
					UsageText: createUsageText("fragment history", []string{generalFlagFragment}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagFragment,
							Required: true,
							Usage:    "fragment ID whose history to display",
						},
						&cli.IntFlag{
							Name:  generalFlagCount,
							Value: defaultHistoryCount,
							Usage: "maximum number of history entries to list, or 0 for every entry",
						},
					},
					Action: createActionCommandWithT[fragmentHistoryArgs](fragmentHistoryAction),
				},
			},
		},
		{
			Name:            "resource",
			Usage:           "work with resources on a machine",
			UsageText:       createUsageText("resource", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:  "enable",
					Usage: "enable resources on a machine part",
					UsageText: createUsageText("resource enable",
						[]string{generalFlagPart, generalFlagResourceName}, true, false),
					Description: `Enable one or more resources (components or services) on a machine part.

Examples:
  # Enable a single resource
  viam resource enable --part UUID --resource-name my-sensor

  # Enable multiple resources at once
  viam resource enable --part UUID --resource-name my-sensor --resource-name arm-1`,
					Flags: append(commonPartFlags,
						&AliasStringSliceFlag{
							cli.StringSliceFlag{
								Name:     generalFlagResourceName,
								Aliases:  []string{generalFlagAliasResource},
								Required: true,
							},
						},
					),
					Action: createActionCommandWithT[resourceEnableDisableArgs](resourceEnableAction),
				},
				{
					Name:  "disable",
					Usage: "disable resources on a machine part",
					UsageText: createUsageText("resource disable",
						[]string{generalFlagPart, generalFlagResourceName}, true, false),
					Description: `Disable one or more resources (components or services) on a machine part.
Disabled resources will not start on the machine.

Examples:
  # Disable a single resource
  viam resource disable --part UUID --resource-name my-sensor

  # Disable multiple resources at once
  viam resource disable --part UUID --resource-name my-sensor --resource-name arm-1`,
					Flags: append(commonPartFlags,
						&AliasStringSliceFlag{
							cli.StringSliceFlag{
								Name:     generalFlagResourceName,
								Aliases:  []string{generalFlagAliasResource},
								Required: true,
							},
						},
					),
					Action: createActionCommandWithT[resourceEnableDisableArgs](resourceDisableAction),
				},
				{
					Name:  "update",
					Usage: "update a resource on a machine part",
					UsageText: createUsageText("resource update",
						[]string{generalFlagPart, generalFlagResourceName, generalFlagConfig}, true, false),
					Description: `Update the attributes of an existing resource. The --config flag accepts inline JSON
or a path to a JSON file. Your new attributes will completely replace the existing attributes
An empty json will delete all attributes.

Examples:
  # Set an attribute
  viam resource update --part UUID \
    --resource-name my-sensor --config '{"pin": "38"}'

  # Update from a JSON file
  viam resource update --part UUID \
    --resource-name my-sensor --config /path/to/updates.json

  # Delete an attribute by passing an empty value
  viam resource update --part UUID \
    --resource-name my-sensor --config '{"pin": ""}'`,
					Flags: append(commonPartFlags,
						&AliasStringFlag{
							cli.StringFlag{
								Name:     generalFlagResourceName,
								Aliases:  []string{generalFlagAliasResource},
								Required: true,
							},
						},
						&cli.StringFlag{Name: generalFlagConfig, Required: true},
					),
					Action: createActionCommandWithT[machinesPartUpdateResourceArgs](machinesPartUpdateResourceAction),
				},
			},
		},
		{
			Name:            "metadata",
			Usage:           "manage the metadata attached to your orgs, locations, machines, and/or machine parts",
			UsageText:       createUsageText("metadata", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "read",
					Usage:     "read metadata attached to your orgs, locations, machines, and/or machine parts",
					UsageText: "Provide at least one of the identifiers using CLI arguments to fetch the corresponding metadata.",
					Flags: []cli.Flag{
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagOrgID,
								Aliases: []string{generalFlagAliasOrg, generalFlagOrganization},
								Usage:   "ID of the organization you want to read the metadata from",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagLocationID,
								Aliases: []string{generalFlagLocation},
								Usage:   "ID of the location you want to read the metadata from",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagMachineID,
								Aliases: []string{generalFlagMachine, generalFlagAliasRobotID, generalFlagAliasRobot},
								Usage:   "ID of the machine you want to read the metadata from",
							},
						},
						&AliasStringFlag{
							cli.StringFlag{
								Name:    generalFlagPartID,
								Aliases: []string{generalFlagPart},
								Usage:   "ID of the machine part you want to read the metadata from",
							},
						},
					},
					Action: createActionCommandWithT[metadataReadArgs](MetadataReadAction),
				},
			},
		},
		{
			Name:            "xacro",
			Usage:           "tools for working with xacro files",
			UsageText:       createUsageText("xacro", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "convert",
					Usage:     "convert a xacro file to URDF",
					UsageText: createUsageText("xacro convert", []string{xacroFlagInputFile, xacroFlagOutputFile}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     xacroFlagInputFile,
							Required: true,
							Usage:    "file to be expanded into urdf format",
						},
						&cli.StringFlag{
							Name:     xacroFlagOutputFile,
							Required: true,
							Usage:    "name of urdf file",
						},
						&cli.StringSliceFlag{
							Name:  generalFlagArgs,
							Usage: "xacro arguments to pass through (e.g., --args name:=ur20). Required if the xacro file uses <xacro:arg> tags",
						},
						&cli.StringFlag{
							Name:  xacroFlagROSDistro,
							Usage: "ROS distribution to use (auto-detected from docker image if not specified)",
						},
						&cli.StringFlag{
							Name:  xacroFlagDockerImg,
							Usage: "docker image to use for xacro processing",
							Value: "osrf/ros:humble-desktop",
						},
						&cli.StringFlag{
							Name:  xacroFlagPackageXML,
							Usage: "path to package.xml if not in current directory",
						},
						&cli.BoolFlag{
							Name:  generalFlagDryRun,
							Usage: "show the docker command without executing it",
						},
						&cli.BoolFlag{
							Name:  xacroFlagCollapseFixedJnts,
							Usage: "collapse fixed joint chains to ensure only one end-effector exists",
						},
						&cli.BoolFlag{
							Name:  xacroFlagInstallPackages,
							Usage: "install ros-<distro>-xacro (required for the default image). Disable only if your custom image already includes xacro",
							Value: true,
						},
					},
					Action: createActionCommandWithT[xacroConvertArgs](XacroConvertAction),
				},
			},
		},
		{
			Name:            "kinematics",
			Usage:           "tools for working with kinematic model files",
			UsageText:       createUsageText("kinematics", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:  "convert",
					Usage: "convert a URDF, SVA or DH file to a kinematic model file with its meshes beside it",
					UsageText: createUsageText("kinematics convert",
						[]string{kinematicsFlagInputFile, kinematicsFlagOutputFile}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     kinematicsFlagInputFile,
							Required: true,
							Usage:    "URDF, SVA or DH file to convert",
						},
						&cli.StringFlag{
							Name:     kinematicsFlagOutputFile,
							Required: true,
							Usage:    "kinematic model file to write, with its meshes written beside it under meshes/",
						},
						&cli.StringFlag{
							Name:  kinematicsFlagPackageRoot,
							Usage: "directory that package:// mesh paths resolve under, for a URDF that is not at its package root",
						},
						&cli.StringFlag{
							Name: kinematicsFlagOutputFrame,
							Usage: "link or joint of a URDF that the model's pose is taken at, such as a tool center point, " +
								"in place of its end effector or, for a URDF that branches, the link its branches share. " +
								"A joint's frame is its child link's",
						},
						&cli.FloatFlag{
							Name:        kinematicsFlagDecimate,
							Usage:       "fraction of triangles to keep in each collision mesh, in (0, 1]",
							DefaultText: "1, no decimation",
						},
					},
					Action: createActionCommandWithT[kinematicsConvertArgs](KinematicsConvertAction),
				},
			},
		},
		{
			Name:            "module",
			Usage:           "manage your modules in Viam's registry",
			UsageText:       createUsageText("module", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name: "local-app-testing",
					Usage: "test your viam application locally. This will stand up a local proxy at http://localhost:8012 to simulate " +
						"the Viam app server. If testing a single-machine app you MUST provide the machine-id parameter, " +
						"omit it to test a multi-machine app.",
					UsageText: createUsageText("module local-app-testing",
						[]string{"app-url", "machine-id"}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     "app-url",
							Usage:    "url where local app is running (including port number), e.g http://localhost:5000",
							Required: true,
						},
						&cli.StringFlag{
							Name: "machine-id",
							Usage: "for single-machine Viam apps: machine ID of the machine you want to test with, you can get it at " +
								"https://app.viam.com/fleet/machines",
							Required: false,
						},
					},
					Action: createActionCommandWithT[localAppTestingArgs](LocalAppTestingAction),
				},
				{
					Name:  "create",
					Usage: "create & register a module on app.viam.com",
					Description: `Creates a module in app.viam.com to simplify code deployment.
Ex: 'viam module create --name my-great-module --org-id <my org id>'
Will create the module and a corresponding meta.json file in the current directory.

If your org has set a namespace in app.viam.com then your module name will be 'my-namespace:my-great-module' and
you won't have to pass a namespace or org-id in future commands. Otherwise there will be no namespace
and you will have to provide the org-id to future cli commands. You cannot make your module public until you claim a namespace.

After creation, use 'viam module update' to push your new module to app.viam.com.`,
					UsageText: createUsageText("module create", []string{generalFlagName}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:     generalFlagName,
							Usage:    "name of your module (cannot be changed once set)",
							Required: true,
						},
						&cli.StringFlag{
							Name:  moduleFlagPublicNamespace,
							Usage: "the public namespace where the module will reside (alternative way of specifying the org id)",
						},
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "id of the organization that will host the module",
						},
						&cli.BoolFlag{
							Name:  moduleCreateLocalOnly,
							Usage: "create a meta.json file for local use, but don't create the module on the backend",
						},
					},
					Action: createActionCommandWithT[createModuleActionArgs](CreateModuleAction),
				},
				{
					Name:      "add-app",
					Usage:     "generate a new web app and add it to an existing Go module",
					UsageText: createUsageText("module add-app", nil, false, false),
					Description: `Adds a web application to a Go module created with 'viam module generate'.
Run this command from within the module directory.`,
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  moduleFlagAppName,
							Usage: "name for the app",
						},
						&cli.StringFlag{
							Name:  moduleFlagAppType,
							Usage: formatAcceptedValues("app type", "single_machine", "multi_machine"),
						},
						&cli.BoolFlag{
							Name:   generalFlagDryRun,
							Usage:  "indicate a dry test run, so skip regular checks",
							Hidden: true,
						},
					},
					Action: createActionCommandWithT[addAppArgs](AddAppAction),
				},
				{
					Name:      "add-model",
					Usage:     "generate a new model and add it to an existing module",
					UsageText: createUsageText("module add-model", nil, false, false),
					Description: `Adds a new resource model to a module created with 'viam module generate'.
Run this command from within the module directory.`,
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name: generalFlagResourceSubtype,
							Usage: "resource subtype for the new model, for example arm, camera, or motion. see " +
								"https://docs.viam.com/reference/glossary/#term-subtype for more details",
						},
						&cli.StringFlag{
							Name:  generalFlagModelName,
							Usage: "name for the new model implementation, for example 'my-arm'",
						},
						&cli.BoolFlag{
							Name:   generalFlagDryRun,
							Usage:  "indicate a dry test run, so skip regular checks",
							Hidden: true,
						},
					},
					Action: createActionCommandWithT[addModelArgs](AddModelAction),
				},
				{
					Name:      "generate",
					Usage:     "generate a new modular resource via prompts",
					UsageText: createUsageText("module generate", nil, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  moduleFlagGenerateType,
							Usage: formatAcceptedValues("type of project to generate", "module", "app", "module+app"),
						},
						&cli.StringFlag{
							Name:  generalFlagName,
							Usage: "(module only) name to use for module. for example, a module that contains sensor implementations might be named 'sensors'",
						},
						&cli.StringFlag{
							Name:  moduleFlagLanguage,
							Usage: formatAcceptedValues("(module only) language to use for module", supportedModuleGenLanguages...),
						},
						&cli.StringFlag{
							Name:  moduleFlagVisibility,
							Usage: formatAcceptedValues("module visibility", visibilityOption...),
						},
						&cli.StringFlag{
							Name: moduleFlagPublicNamespace,
							Usage: "namespace or organization ID of module. " +
								"must be either a valid organization ID, or a namespace that exists within a user organization. " +
								"find both on your organization's settings page",
						},
						&cli.StringFlag{
							Name: generalFlagResourceSubtype,
							Usage: "(module only) resource subtype to use in module, for example arm, camera, or motion. see " +
								"https://docs.viam.com/reference/glossary/#term-subtype for more details",
						},
						// This is unnecessary and creates a gotcha for users. Kept here
						// because it's technically breaking to remove it, but it's hidden
						// and serves no purpose.
						&cli.StringFlag{
							Name:   moduleFlagResourceType,
							Hidden: true,
						},
						&cli.StringFlag{
							Name: generalFlagModelName,
							Usage: "(module only) name for the particular resource subtype implementation." +
								" for example, a sensor model that detects moisture might be named 'moisture'",
						},
						&cli.BoolFlag{
							Name:  moduleFlagRegister,
							Usage: "register module with Viam to associate with your organization",
						},
						&cli.BoolFlag{
							Name:   generalFlagDryRun,
							Usage:  "indicate a dry test run, so skip regular checks",
							Hidden: true,
						},
						&cli.StringFlag{
							Name:  moduleFlagAppName,
							Usage: "(app only) name for the app",
						},
						&cli.StringFlag{
							Name:  moduleFlagAppType,
							Usage: formatAcceptedValues("(app only) app type", "single_machine", "multi_machine"),
						},
					},
					Action: createActionCommandWithT[generateModuleArgs](GenerateModuleAction),
				},
				{
					Name:      "inline-bundle",
					Usage:     "write inline-module shells and per-API stub sections for this RDK tag",
					UsageText: createUsageText("module inline-bundle", nil, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  "out",
							Usage: "directory to write go/<tag>/catalog.json and python/<version>/catalog.json",
							Value: "inline-bundle",
						},
					},
					Action: createActionCommandWithT[inlineBundleArgs](InlineBundleAction),
				},
				{
					Name:      "update",
					Usage:     "update a module's metadata on app.viam.com",
					UsageText: createUsageText("module update", nil, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      moduleFlagPath,
							Usage:     "path to meta.json",
							Value:     "./meta.json",
							TakesFile: true,
						},
					},
					Action: createActionCommandWithT[updateModuleArgs](UpdateModuleAction),
				},
				{
					Name: "lint-manifest",
					Usage: "check meta.json for format errors and registry limits offline; " +
						"passing does not guarantee an upload will succeed",
					UsageText: createUsageText("module lint-manifest", nil, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      moduleFlagPath,
							Usage:     "path to meta.json",
							Value:     "./meta.json",
							TakesFile: true,
						},
					},
					Action: createActionCommandWithT[lintManifestArgs](LintManifestAction),
				},
				{
					Name:      "update-models",
					Usage:     "update a module's metadata file based on models it provides",
					UsageText: createUsageText("module update-models", []string{}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      moduleFlagPath,
							Usage:     "path to meta.json",
							Value:     "./meta.json",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name: moduleFlagBinary,
							Usage: "binary for the module to run (has to work on this os/processor) like ./dist/main; " +
								"if omitted, uses entrypoint from meta.json",
							TakesFile: true,
						},
					},
					Action: createActionCommandWithT[updateModelsArgs](UpdateModelsAction),
				},
				{
					Name:  "upload",
					Usage: "upload a new version of your module",
					Description: `Upload an archive containing your module's file(s) for a specified platform
Example uploading a single file:
viam module upload --version "0.1.0" --platform "linux/amd64" --upload "./bin/my-module"
(this example requires the entrypoint in the meta.json to be "./bin/my-module")

Example uploading a whole directory:
viam module upload --version "0.1.0" --platform "linux/amd64" --upload "./bin"
(this example requires the entrypoint in the meta.json to be inside the bin directory like "./bin/[your path here]")
                      `,
					UsageText: createUsageText("module upload", []string{generalFlagVersion, moduleFlagPlatform, moduleFlagUpload}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      moduleFlagPath,
							Usage:     "path to meta.json",
							Value:     "./meta.json",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:  moduleFlagPublicNamespace,
							Usage: "the public namespace where the module resides (alternative way of specifying the org id)",
						},
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "id of the organization that hosts the module",
						},
						&cli.StringFlag{
							Name:  generalFlagName,
							Usage: "name of the module (used if you don't have a meta.json)",
						},
						&cli.StringFlag{
							Name:     generalFlagVersion,
							Usage:    "version of the module to upload (semver2.0) ex: \"0.1.0\"",
							Required: true,
						},
						&cli.StringFlag{
							Name: moduleFlagPlatform,
							Usage: `platform of the binary you are uploading. Must be one of:
                      any           (most Python modules)
                      any/amd64     (most Docker-based modules)
                      any/arm64
                      linux/any     (Python modules that also require OS support)
                      darwin/any
                      linux/amd64
                      linux/arm64
                      linux/arm32v7
                      linux/arm32v6
                      darwin/amd64  (Intel macs)
                      darwin/arm64  (Apple silicon macs)`,
							Required: true,
						},
						&cli.StringSliceFlag{
							Name: generalFlagTags,
							Usage: `extra fields for constraining the platforms to which this binary
                             is deployed. Examples: distro:debian, distro:ubuntu, os_version:22.04,
                             codename:jammy. For a machine to use an upload, all tags must be
                             satisified as well as the --platform field.`,
						},
						&cli.BoolFlag{
							Name:  moduleFlagForce,
							Usage: "skip validation (may result in non-functional versions)",
						},
						&cli.StringFlag{
							Name:     moduleFlagUpload,
							Usage:    "the path to the upload",
							Required: false, // should be true, but set to false to allow for backwards compatibility
						},
					},
					Action: createActionCommandWithT[uploadModuleArgs](UploadModuleAction),
				},
				{
					Name:            "build",
					Usage:           "build your module for different architectures using cloud runners",
					UsageText:       createUsageText("module build", nil, false, true),
					HideHelpCommand: true,
					Description: `Build your module on different operating systems and cpu architectures via cloud runners.
Make sure to add a "build" section to your meta.json.
Example:
{
  "module_id": ...,
  "build": {
    "setup": "./setup.sh",                  // optional - command to install your build dependencies
    "build": "make module.tar.gz",          // command that will build your module
    "path" : "module.tar.gz",               // optional - path to your built module
                                            // (passed to the 'viam module upload' command)
    "arch" : ["linux/amd64", "linux/arm64"] // architectures to build for
  }
}
`,
					Commands: []*cli.Command{
						{
							Name:      "local",
							Usage:     "run your meta.json build command locally",
							UsageText: createUsageText("module build local", nil, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:      moduleFlagPath,
									Usage:     "path to meta.json",
									Value:     "./meta.json",
									TakesFile: true,
								},
							},
							Action: createActionCommandWithT[moduleBuildLocalArgs](ModuleBuildLocalAction),
						},
						{
							Name:  "start",
							Usage: "start a remote build",
							Description: `Start a cloud build of your module and publish a new registry version.

By default the build is run from a git ref of the repository in your meta.json's
"url" field (use --ref/--token to control the checkout).

Pass --from-source to instead package your local source directory and upload it to
the cloud builder, without requiring a git push. The --ref and --token flags are
ignored in this mode; use --path to point at the source directory to upload.

Example:
viam module build start --version 0.5.0
viam module build start --version 0.5.0 --from-source --platforms linux/amd64,linux/arm64 --wait

When using --from-source, .gitignore is honored when packaging the source directory.`,
							UsageText: createUsageText("module build start", []string{generalFlagVersion}, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:      moduleFlagPath,
									Usage:     "path to meta.json",
									Value:     "./meta.json",
									TakesFile: true,
								},
								&cli.StringFlag{
									Name:     generalFlagVersion,
									Usage:    "version of the module to upload (semver2.0) ex: \"0.1.0\"",
									Required: true,
								},
								&cli.BoolFlag{
									Name: moduleBuildFlagFromSource,
									Usage: "package your local source directory and upload it to the cloud builder " +
										"instead of building from a git ref",
								},
								&cli.StringFlag{
									Name:      generalFlagPath,
									Usage:     "(--from-source only) path to the local source directory to upload",
									Value:     ".",
									TakesFile: true,
								},
								&cli.StringFlag{
									Name:  moduleBuildFlagRef,
									Usage: "git ref to clone when building your module. This can be a branch name or a commit hash",
									Value: "main",
								},
								&cli.StringFlag{
									Name:  moduleBuildFlagToken,
									Usage: "checkout token for private repos, not necessary for public repos",
								},
								&cli.StringFlag{
									Name:  moduleBuildFlagWorkdir,
									Usage: "use this to indicate that your meta.json is in a subdirectory of your repo. --module flag should be relative to this",
									Value: ".",
								},
								&cli.StringSliceFlag{
									Name: moduleBuildFlagPlatforms,
									// would use 'DefaultText' key, but defaults don't show for slice flags
									Usage: "list of platforms to build, e.g. linux/amd64,linux/arm64 (default: build.arch in meta.json)",
								},
								&cli.StringFlag{
									Name:  moduleBuildFlagBuilder,
									Usage: formatAcceptedValues("target build service", "default", "viam-cloudbuild-test"),
									Value: "default",
								},
								&cli.BoolFlag{
									Name: moduleBuildFlagWait,
									Usage: "(--from-source only) wait for the build to finish; surface failed-platform logs " +
										"and a non-zero exit code on failure",
								},
								&cli.BoolFlag{
									Name:  generalFlagNoProgress,
									Usage: "(--from-source only) hide the progress spinner",
								},
							},
							Action: createActionCommandWithT[moduleBuildStartArgs](ModuleBuildStartAction),
						},
						{
							Name:      "list",
							Usage:     "check on the status of your cloud builds",
							UsageText: createUsageText("module build list", nil, true, false),
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:      moduleFlagPath,
									Usage:     "path to meta.json",
									Value:     "./meta.json",
									TakesFile: true,
								},
								&cli.IntFlag{
									Name:        generalFlagCount,
									Usage:       "number of builds to list",
									Aliases:     []string{"c"},
									DefaultText: "all",
								},
								&cli.StringFlag{
									Name:  generalFlagID,
									Usage: "restrict output to just return builds that match this id",
								},
							},
							Action: createActionCommandWithT[moduleBuildListArgs](ModuleBuildListAction),
						},
						{
							Name:      "logs",
							Aliases:   []string{"log"},
							Usage:     "get the logs from one of your cloud builds",
							UsageText: createUsageText("module build logs", []string{generalFlagID}, true, false),
							Flags: []cli.Flag{
								&AliasStringFlag{
									cli.StringFlag{
										Name:     moduleBuildFlagID,
										Usage:    "build that you want to get the logs for",
										Aliases:  []string{generalFlagID},
										Required: true,
									},
								},
								&cli.StringFlag{
									Name:        moduleFlagPlatform,
									Usage:       "build platform to get the logs for. Ex: linux/arm64.",
									DefaultText: "all platforms",
								},
								&cli.BoolFlag{
									Name:  moduleBuildFlagWait,
									Usage: "wait for the build to finish before outputting any logs",
								},
								&cli.BoolFlag{
									Name:  moduleBuildFlagGroupLogs,
									Usage: "write ::group:: commands so github action logs collapse",
								},
							},
							Action: createActionCommandWithT[moduleBuildLogsArgs](ModuleBuildLogsAction),
						},
						{
							Name:      "link-repo",
							Usage:     "link a GitHub repository to your module",
							UsageText: createUsageText("module build link-repo", nil, true, false),
							Description: `
This command connects a Viam module to a GitHub repository so that repo actions can trigger builds and releases of your module.

This won't work unless you have an existing installation of our GitHub app on your GitHub org. (Details to follow).`,
							// TODO(APP-3604): unhide when this is shipped externally
							Hidden: true,
							Flags: []cli.Flag{
								&cli.StringFlag{
									Name:  moduleBuildFlagOAuthLink,
									Usage: "ID of the oauth link between your GitHub org and Viam. Only required if you have more than one link",
								},
								&cli.StringFlag{
									Name:        moduleFlagPath,
									Usage:       "your module's ID in org-id:name or public-namespace:name format",
									DefaultText: "meta.json file in current directory",
								},
								&cli.StringFlag{
									Name:  moduleBuildFlagRepo,
									Usage: "your github repository in account/repository form (e.g. viamrobotics/rdk, not github.com/viamrobotics/rdk)",
								},
							},
							Action: createActionCommandWithT[moduleBuildLinkRepoArgs](ModuleBuildLinkRepoAction),
						},
					},
				},
				{
					Name:      "restart",
					Usage:     "restart a currently-running module",
					UsageText: createUsageText("module restart", nil, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:        generalFlagPartID,
							Usage:       "part ID of machine. get from 'Live/Offline' dropdown in the web app",
							DefaultText: "/etc/viam.json",
						},
						&cli.StringFlag{
							Name:  moduleFlagPath,
							Usage: "path to a meta.json. used for module ID. can be overridden with --id or --name",
							Value: "meta.json",
						},
						&cli.StringFlag{
							Name:  generalFlagName,
							Usage: "name of module to restart. pass at most one of --name, --id",
						},
						&cli.StringFlag{
							Name:  generalFlagID,
							Usage: "ID of module to restart, for example viam:wifi-sensor. pass at most one of --name, --id",
						},
						&cli.StringFlag{
							Name:      moduleBuildFlagCloudConfig,
							Usage:     "provide the location of the viam.json file, used to look up the part ID using the machine ID. Alternative to --part-id.",
							Value:     "/etc/viam.json",
							TakesFile: true,
						},
					},
					Action: createActionCommandWithT[moduleRestartArgs](ModuleRestartAction),
				},
				{
					Name:      "reload-local",
					Usage:     "build a module locally and run it on a target machine. rebuild & restart if already running",
					UsageText: createUsageText("module reload-local", nil, true, false),
					Description: `Example invocations:

	# A full reload command. This will build your module, send the tarball to the machine with given part ID,
	# and configure or restart it.
	viam module reload-local --part-id UUID

	# Reload from an already-built module, without performing a new local build.
	viam module reload-local --no-build

	# Run viam module reload on a mac and use the downloaded viam.json file instead of --part-id
	viam module reload-local --cloud-config ~/Downloads/viam-mac-main.json

	# Specify a component/service model (and optionally a name) to add to the config along with
	# the module (the API is automatically looked up from meta.json)
	# By default, no resources are added when a module is reloaded
	viam module reload-local --model-name acme:module-name:mybase --resource-name my-resource

	# Build and configure a module running on your local machine without shipping a tarball.
	viam module reload-local --local

	# Upload an already-built tarball without requiring build.path in meta.json.
	viam module reload-local --file module.tar.gz --part-id UUID`,
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:        generalFlagPartID,
							Usage:       "part ID of machine. get from 'Live/Offline' dropdown in the web app",
							DefaultText: "The part ID present in the cloud credentials at /etc/viam.json",
						},
						&cli.StringFlag{
							Name:  moduleFlagPath,
							Usage: "path to a meta.json. its module ID is the module that is configured and restarted",
							Value: "meta.json",
						},
						&cli.BoolFlag{
							Name:  moduleBuildFlagNoBuild,
							Usage: "don't do build step",
						},
						&cli.StringFlag{
							Name:      moduleFlagFile,
							Usage:     "path to a module tarball to upload. implies --no-build and does not require build.path in meta.json",
							TakesFile: true,
						},
						&cli.BoolFlag{
							Name:  moduleFlagLocal,
							Usage: "if the target machine is localhost, run the entrypoint directly rather than transferring a bundle",
						},
						&cli.BoolFlag{
							Name:  generalFlagNoProgress,
							Usage: "hide progress of the file transfer",
						},
						&cli.StringFlag{
							Name:        moduleFlagHomeDir,
							Usage:       "remote machine home directory under which <home>/.viam is used as the module destination",
							DefaultText: "the machine is asked for its VIAM_HOME",
						},
						&cli.StringFlag{
							Name:      moduleBuildFlagCloudConfig,
							Usage:     "provide the location of the viam.json file, used to look up the part ID using the machine ID. Alternative to --part-id.",
							Value:     "/etc/viam.json",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:        generalFlagModelName,
							Usage:       "if passed, creates a resource in the part config with the given model triple",
							DefaultText: "Don't create a new resource",
						},
						&cli.StringFlag{
							Name:  moduleBuildFlagWorkdir,
							Usage: "use this to indicate that your meta.json is in a subdirectory of your repo. --module flag should be relative to this",
							Value: ".",
						},
						&cli.StringFlag{
							Name:        generalFlagResourceName,
							Usage:       "use with model-name to name the newly added resource",
							DefaultText: "resource type with a unique numerical suffix",
						},
					},
					Action: createActionCommandWithT[reloadModuleArgs](ReloadModuleLocalAction),
				},
				{
					Name:      "reload",
					Usage:     "build a module in the cloud and run it on a target machine. rebuild & restart if already running",
					UsageText: createUsageText("module reload", nil, true, false),
					Description: `Example invocations:

	# A full reload command. This will build your module in the cloud, and the machine will
	# download the package directly.
	viam module reload --part-id UUID

	# Run viam module reload on a mac and use the downloaded viam.json file instead of --part-id
	viam module reload --cloud-config ~/Downloads/viam-mac-main.json

	# Specify a component/service model (and optionally a name) to add to the config along with
	# the module (the API is automatically looked up from meta.json)
	# By default, no resources are added when a module is reloaded
	viam module reload --model-name acme:module-name:mybase --resource-name my-resource

	# Trigger a reload build of a module located in a different directory than the current workdir
	viam module reload --module-name part-id UUID --path /path/to/module/dir/`,
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:        generalFlagPartID,
							Usage:       "part ID of machine. get from 'Live/Offline' dropdown in the web app",
							DefaultText: "The part ID present in the cloud credentials at /etc/viam.json",
						},
						&cli.StringFlag{
							Name:  moduleFlagPath,
							Usage: "relative path to a meta.json from workdir (default: ./). its module ID identifies the module to reload",
							Value: "meta.json",
						},
						&cli.StringFlag{
							Name:      moduleBuildFlagCloudConfig,
							Usage:     "provide the location of the viam.json file, used to look up the part ID using the machine ID. Alternative to --part-id.",
							Value:     "/etc/viam.json",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:        generalFlagModelName,
							Usage:       "if passed, creates a resource in the part config with the given model triple",
							DefaultText: "Don't create a new resource",
						},
						&cli.StringFlag{
							Name:  moduleBuildFlagWorkdir,
							Usage: "use this to indicate that your meta.json is in a subdirectory of your repo. --module flag should be relative to this",
							Value: ".",
						},
						&cli.StringFlag{
							Name:        generalFlagResourceName,
							Usage:       "use with model-name to name the newly added resource",
							DefaultText: "resource type with a unique numerical suffix",
						},
						&cli.StringFlag{
							Name:        generalFlagPath,
							Usage:       "the path to the root of the module's git repo to build",
							DefaultText: ".",
							TakesFile:   true,
						},
						&cli.StringFlag{
							Name:  moduleFlagAnnotation,
							Usage: "annotation to describe the purpose of the reload build",
						},
						&cli.StringFlag{
							Name:  moduleBuildFlagBuilder,
							Usage: formatAcceptedValues("target build service", "default", "viam-cloudbuild-test"),
							Value: "default",
						},
					},
					Action: createActionCommandWithT[reloadModuleArgs](ReloadModuleAction),
				},
				{
					Name:      "download",
					Usage:     "download a module package from the registry",
					UsageText: createUsageText("module download", []string{}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      generalFlagDestination,
							Usage:     "output directory for downloaded package",
							Value:     ".",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:        generalFlagID,
							Usage:       "module ID as org-id:name or namespace:name",
							DefaultText: "will try to read from meta.json",
						},
						&cli.StringFlag{
							Name:  generalFlagVersion,
							Usage: "version of the requested package. can be `latest` to get the most recent version",
							Value: "latest",
						},
						&cli.StringFlag{
							Name:        moduleFlagPlatform,
							Usage:       "platform like 'linux/amd64'",
							DefaultText: "platform of the CLI binary",
						},
					},
					Action: createActionCommandWithT[downloadModuleFlags](DownloadModuleAction),
				},
				{
					Name:      "versions",
					Usage:     "list a module's released versions and their platforms",
					UsageText: createUsageText("module versions", []string{}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:        generalFlagID,
							Usage:       "module ID as org-id:name or namespace:name",
							DefaultText: "will try to read from meta.json",
						},
						&cli.BoolFlag{
							Name:  generalFlagLatest,
							Usage: "print the latest version for each platform instead of the full list",
						},
						&cli.IntFlag{
							Name:        generalFlagCount,
							Usage:       "show only the N newest versions",
							DefaultText: "all versions",
						},
					},
					Action: createActionCommandWithT[moduleVersionsFlags](ModuleVersionsAction),
				},
			},
		},
		{
			Name:            "packages",
			Usage:           "work with packages",
			UsageText:       createUsageText("packages", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "export",
					Usage:     "download a package from Viam cloud",
					UsageText: createUsageText("packages export", []string{generalFlagType}, false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      generalFlagDestination,
							Usage:     "output directory for downloaded package",
							Value:     ".",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:        generalFlagOrgID,
							Usage:       "organization ID or namespace of the requested package",
							DefaultText: "default-org value if set, else will try to read from meta.json",
						},
						&cli.StringFlag{
							Name:        generalFlagName,
							Usage:       "name of the requested package",
							DefaultText: "will try to read from meta.json",
						},
						&cli.StringFlag{
							Name:  generalFlagVersion,
							Usage: "version of the requested package. can be `latest` to get the most recent version",
							Value: "latest",
						},
						&cli.StringFlag{
							Name:     generalFlagType,
							Required: true,
							Usage:    formatAcceptedValues("type of the requested package", packageTypes...),
						},
					},
					Action: createActionCommandWithT[packageExportArgs](PackageExportAction),
				},
				{
					Name:  "upload",
					Usage: "upload a package to Viam cloud",
					UsageText: createUsageText("packages upload",
						[]string{generalFlagPath, generalFlagOrgID, generalFlagName, generalFlagVersion, generalFlagType},
						false, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      generalFlagPath,
							Required:  true,
							Usage:     "path to package for upload",
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID of the requested package",
						},
						&cli.StringFlag{
							Name:     generalFlagName,
							Required: true,
							Usage:    "name of the requested package",
						},
						&cli.StringFlag{
							Name:     generalFlagVersion,
							Required: true,
							Usage:    "version of the requested package. can be `latest` to get the most recent version",
						},
						&cli.StringFlag{
							Name:     generalFlagType,
							Required: true,
							Usage:    formatAcceptedValues("type of the requested package", packageTypes...),
						},
						&cli.StringFlag{
							Name: packageFlagFramework,
							Usage: formatAcceptedValues(
								"framework for an ml_model being uploaded. Required if packages is of type 'ml_model'", modelFrameworks...,
							),
						},
						&cli.StringFlag{
							Name: packageFlagModelType,
							Usage: formatAcceptedValues(
								"type of the model for an ml_model being uploaded. Required if packages is of type 'ml_model'", modelTypes...,
							),
						},
						&cli.StringSliceFlag{
							Name:  mlTrainingFlagModuleResource,
							Usage: "module resource to deploy along with the ML model, as a model triple (namespace:module:model).",
						},
					},
					Action: createActionCommandWithT[packageUploadArgs](PackageUploadAction),
				},
			},
		},
		{
			Name:            "training-script",
			Usage:           "manage training scripts for custom ML training",
			UsageText:       createUsageText("training-script", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:      "upload",
					Usage:     "upload ML training scripts for custom ML training",
					UsageText: createUsageText("training-script upload", []string{generalFlagOrgID, generalFlagPath, mlTrainingFlagName}, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      generalFlagPath,
							Usage:     "path to ML training scripts for upload",
							Required:  true,
							TakesFile: true,
						},
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID that will host the scripts",
						},
						&cli.StringFlag{
							Name:     mlTrainingFlagName,
							Usage:    "name of the ML training script to upload",
							Required: true,
						},
						&cli.StringFlag{
							Name:  generalFlagVersion,
							Usage: "version of the ML training script to upload",
						},
						&cli.StringFlag{
							Name:     mlTrainingFlagFramework,
							Usage:    formatAcceptedValues("framework of the ML training script to upload", modelFrameworks...),
							Required: true,
						},
						&cli.StringSliceFlag{
							Name:  mlTrainingFlagModuleResource,
							Usage: "module resource to deploy along with the ML model, as a model triple (namespace:module:model).",
						},
						&cli.StringFlag{
							Name:  generalFlagType,
							Usage: formatAcceptedValues("task type of the ML training script to upload", modelTypes...),
						},
						&cli.BoolFlag{
							Name:  mlTrainingFlagDraft,
							Usage: "indicate draft mode, drafts will not be viewable in the registry",
						},
						&cli.StringFlag{
							Name:  mlTrainingFlagURL,
							Usage: "url of Github repository associated with the training scripts",
						},
						&cli.StringFlag{
							Name:     mlTrainingFlagVisibility,
							Usage:    formatAcceptedValues("visibility of the training script", "public", "private"),
							Required: false,
						},
					},
					Action: createActionCommandWithT[mlTrainingUploadArgs](MLTrainingUploadAction),
				},
				{
					Name:  "update",
					Usage: "update ML training scripts for custom ML training",
					UsageText: createUsageText(
						"training-script update", []string{generalFlagOrgID, mlTrainingFlagName, mlTrainingFlagVisibility}, true, false,
					),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:  generalFlagOrgID,
							Usage: "organization ID that hosts the scripts",
						},
						&cli.StringFlag{
							Name:     mlTrainingFlagName,
							Usage:    "name of the ML training script to update",
							Required: true,
						},
						&cli.StringFlag{
							Name:     mlTrainingFlagVisibility,
							Usage:    formatAcceptedValues("visibility of the registry item", "public", "private"),
							Required: true,
						},
						&cli.StringFlag{
							Name:  mlTrainingFlagDescription,
							Usage: "description of the ML training script",
						},
						&cli.StringFlag{
							Name:  mlTrainingFlagURL,
							Usage: "url of Github repository associated with the training scripts",
						},
						&cli.StringFlag{
							Name:  mlTrainingFlagFramework,
							Usage: formatAcceptedValues("framework of the ML training script", modelFrameworks...),
						},
						&cli.StringSliceFlag{
							Name:  mlTrainingFlagModuleResource,
							Usage: "module resource to deploy along with the ML model, as a model triple (namespace:module:model).",
						},
					},
					Action: createActionCommandWithT[mlTrainingUpdateArgs](MLTrainingUpdateAction),
				},
				{
					Name:  "test-local",
					Usage: "test training script locally using Docker",
					UsageText: createUsageText("training-script test-local", []string{
						trainFlagDatasetRoot, trainFlagTrainingScriptDirectory,
						trainFlagDatasetFile, trainFlagContainerID, trainFlagModelOutputDirectory,
					}, true, false),
					Description: `Test your training script locally before submitting to the cloud. This runs your training script 
in a Docker container using the same environment as cloud training.

REQUIREMENTS:
  - Docker must be installed and running
  - Training script directory must contain model/training.py and setup.py.
  - Dataset root directory must contain:
    * dataset.jsonl (or the file specified with --dataset-file)
    * All image files referenced in the dataset (using relative paths from dataset root)

DATASET ORGANIZATION:
  The dataset root should be organized so that image paths in dataset.jsonl are relative to it.
  If downloaded with the 'viam dataset export' command, this will happen automatically.
  For example:
    dataset_root/
      ├── dataset.jsonl         (contains paths like "data/images/cat.jpg")
      └── data/
          └── images/
              └── cat.jpg

NOTES:
  - Training containers only support linux/x86_64 (amd64) architecture
  - Ensure Docker Desktop has sufficient resources allocated (memory, CPU)
  - The container's working directory will be set to the dataset root, so relative paths resolve correctly
  - Model output will be saved to the specified output directory on your host machine
  - If using Windows, ensure the dataset file path is in Linux format by passing --force-linux-path to the 'viam dataset export' command
`,
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name: trainFlagDatasetRoot,
							Usage: "path to the dataset root directory (where dataset.jsonl and image files are located)." +
								" This is where you ran the 'viam dataset export' command from. The container will be mounted to this directory",
							Required: true,
						},
						&cli.StringFlag{
							Name:  trainFlagDatasetFile,
							Usage: "relative path to the dataset file from the dataset root. Defaults to dataset.jsonl",
							Value: "dataset.jsonl",
						},
						&cli.StringFlag{
							Name:     trainFlagTrainingScriptDirectory,
							Usage:    "path to the training script directory (must contain setup.py and model/training.py)",
							Required: true,
						},
						&cli.StringFlag{
							Name:     trainFlagContainerID,
							Usage:    "ID of the ml training container to use",
							Required: true,
						},
						&cli.StringFlag{
							Name:  trainFlagModelOutputDirectory,
							Usage: "directory where the trained model will be saved. Defaults to current directory",
							Value: ".",
						},
						&cli.StringSliceFlag{
							Name:  trainFlagCustomArgs,
							Usage: "custom arguments to pass to the training script (format: key=value)",
						},
					},
					Action: createActionCommandWithT[mlTrainingScriptTestLocalArgs](MLTrainingScriptTestLocalAction),
				},
			},
		},
		{
			Name:  "infer",
			Usage: "run cloud hosted inference on an image",
			UsageText: createUsageText("infer", []string{
				generalFlagOrgID, inferenceFlagBinaryDataID, inferenceFlagModelOrgID, generalFlagModelName, inferenceFlagModelVersion,
			}, true, false),
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:  generalFlagOrgID,
					Usage: "organization ID that is executing the inference job",
				},
				&cli.StringFlag{
					Name:     inferenceFlagBinaryDataID,
					Usage:    "binary data ID of the image to run inference on",
					Required: true,
				},
				&cli.StringFlag{
					Name:     inferenceFlagModelOrgID,
					Usage:    "organization ID that hosts the model to use to run inference",
					Required: true,
				},
				&cli.StringFlag{
					Name:     generalFlagModelName,
					Usage:    "name of the model to use to run inference",
					Required: true,
				},
				&cli.StringFlag{
					Name:     inferenceFlagModelVersion,
					Usage:    "version of the model to use to run inference",
					Required: true,
				},
			},
			Action: createActionCommandWithT[mlInferenceInferArgs](MLInferenceInferAction),
		},
		{
			Name:      "version",
			Usage:     "print version info for this program",
			UsageText: createUsageText("version", nil, false, false),
			Action:    createActionCommandWithT[emptyArgs](VersionAction),
		},
		{
			Name:      "update",
			Usage:     "update the CLI to the latest version",
			UsageText: createUsageText("update", nil, false, false),
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:  generalFlagNoProgress,
					Usage: "hide progress during update",
				},
			},
			Action: createActionCommandWithT[updateArgs](UpdateCLIAction),
		},
		{
			Name:            "skills",
			Usage:           "install the Viam skill for AI coding agents",
			UsageText:       createUsageText("skills", nil, false, true),
			HideHelpCommand: true,
			Commands: []*cli.Command{
				{
					Name:  "install",
					Usage: "install the Viam skill, which teaches AI coding agents how to use Viam and the viam CLI",
					Description: `Writes the skill to the skills folder of each agent found in your home directory:
~/.claude/skills/using-viam (Claude Code) and ~/.agents/skills/using-viam (agents that read the shared folder:
Codex, Gemini CLI, Copilot CLI and Cursor). ~/.agents/skills is used when ~/.agents or any of ~/.codex, ~/.gemini,
~/.copilot or ~/.cursor exists, and is created if missing.
An earlier copy in those folders is replaced. Later CLI versions refresh the installed copies.

Examples:
  viam skills install
  # install into another agent's skills folder, or a project's
  viam skills install --dir=./.claude/skills`,
					UsageText: createUsageText("skills install", nil, true, false),
					Flags: []cli.Flag{
						&cli.StringFlag{
							Name:      skillsFlagDir,
							Usage:     "skills folder to install into instead of the detected agents' folders; the skill goes in <dir>/using-viam",
							TakesFile: true,
						},
					},
					Action: createActionCommandWithT[skillsInstallArgs](SkillsInstallAction),
				},
			},
		},
		{
			Name:  "parse-ftdc",
			Usage: "parse an ftdc file and open a REPL with extra options",
			UsageText: createUsageText(
				"ftdc-parse", []string{generalFlagPath}, false, false,
			),
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:      generalFlagPath,
					Required:  true,
					Usage:     "absolute file path to the ftdc file",
					TakesFile: true,
				},
			},
			Action: createActionCommandWithT[ftdcArgs](FTDCParseAction),
		},
	},
}

// NewApp returns a new app with the CLI API, Writer set to out, and ErrWriter
// set to errOut.
func NewApp(out, errOut io.Writer) *cli.Command {
	app.Writer = out
	app.ErrWriter = errOut
	return app
}
