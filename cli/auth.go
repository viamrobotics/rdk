package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
	"github.com/urfave/cli/v3"
	"go.uber.org/multierr"
	buildpb "go.viam.com/api/app/build/v1"
	datapb "go.viam.com/api/app/data/v1"
	datapipelinespb "go.viam.com/api/app/datapipelines/v1"
	datasetpb "go.viam.com/api/app/dataset/v1"
	mlinferencepb "go.viam.com/api/app/mlinference/v1"
	mltrainingpb "go.viam.com/api/app/mltraining/v1"
	packagepb "go.viam.com/api/app/packages/v1"
	apppb "go.viam.com/api/app/v1"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"golang.org/x/term"

	"go.viam.com/rdk/logging"
)

type authFlow struct {
	clientID string
	scopes   []string
	audience string

	// OpenID Discovery endpoint: see https://openid.net/specs/openid-connect-discovery-1_0.html
	oidcDiscoveryEndpoint string

	disableBrowserOpen bool

	httpClient *http.Client
	logger     logging.Logger
	console    io.Writer
}

const (
	defaultOpenIDDiscoveryPath = "/.well-known/openid-configuration"

	prodAuthDomain = "https://viam-prod.fusionauth.io"
	prodAudience   = "c1e41724-9b29-479f-abcc-7bfbe2e3309a"
	prodClientID   = "c1e41724-9b29-479f-abcc-7bfbe2e3309a" // native client ID

	stgAuthDomain = "https://viam.fusionauth.io"
	stgAudience   = "d7eb6419-301c-4ef1-a5e5-8e8bf28a87c0"
	stgClientID   = "d7eb6419-301c-4ef1-a5e5-8e8bf28a87c0" // native client ID

	defaultWaitInterval = time.Second * 1

	//nolint:gosec
	tokenTypeUserOAuthToken = "user-oauth-token"
)

var errAuthorizationPending = errors.New("authorization pending on user")

type openIDDiscoveryResponse struct {
	TokenEndPoint               string   `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint"`
	UserinfoEndpoint            string   `json:"userinfo_endpoint"`
	ScopesSupported             []string `json:"scopes_supported"`
}

type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
	VerificationURIComplete string `json:"verification_uri_complete"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

type authMethod interface {
	fmt.Stringer
	dialOpts() rpc.DialOption
}

var (
	_ authMethod = (*token)(nil)  // Verify that *token implements authMethod.
	_ authMethod = (*apiKey)(nil) // Verify that *apiKey implements authMethod.
)

// token contains an authorization token and details once logged in.
type token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	IDToken      string    `json:"id_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	TokenType    string    `json:"token_type"`
	TokenURL     string    `json:"token_url"`
	ClientID     string    `json:"client_id"`

	User userData `json:"user_data"`
}

// apiKey holds an id/value pair used to authenticate with app.viam.
type apiKey struct {
	KeyID     string `json:"key_id"`
	KeyCrypto string `json:"key_crypto"`
}

type loginActionArgs struct {
	DisableBrowserOpen bool
}

// LoginAction is the corresponding Action for 'login'.
func LoginAction(ctx context.Context, cmd *cli.Command, args loginActionArgs) error {
	c, err := newViamClientInner(ctx, cmd, args.DisableBrowserOpen)
	if err != nil {
		return err
	}
	return c.loginAction(ctx, cmd)
}

func (c *viamClient) loginAction(ctx context.Context, cmd *cli.Command) error {
	loggedInMessage := func(t *token, alreadyLoggedIn bool) {
		already := "Already l"
		if !alreadyLoggedIn {
			already = "L"
			// only print the viam logo if we are in an interative terminal
			if term.IsTerminal(int(os.Stdout.Fd())) {
				viamLogo(cmd.Root().Writer)
			}
		}

		printf(cmd.Root().Writer, "%sogged in as %q, expires %s", already, t.User.Email,
			t.ExpiresAt.Format("Mon Jan 2 15:04:05 MST 2006"))
	}

	if _, isAPIKey := c.conf.Auth.(*apiKey); isAPIKey {
		warningf(c.c.Root().ErrWriter, "was logged in with an api-key. re-authenticating via user credentials")
	}
	currentToken, _ := c.conf.Auth.(*token) // currentToken can be nil
	if currentToken != nil && !currentToken.isExpired() {
		loggedInMessage(currentToken, true)
		return nil
	}

	var t *token
	var err error
	globalArgs, err := getGlobalArgs(c.c)
	if err != nil {
		return err
	}
	if currentToken != nil && currentToken.canRefresh() {
		t, err = c.authFlow.refreshToken(ctx, currentToken)
		if err != nil {
			debugf(c.c.Root().Writer, globalArgs.Debug, "Token refresh error: %v", err)
			utils.UncheckedError(c.logout()) // clear cache if failed to refresh
		}
	}
	if t == nil { // either there was no current token, or the current token couldn't be refreshed
		t, err = c.authFlow.loginAsUser(ctx, c.c)
		if err != nil {
			debugf(c.c.Root().Writer, globalArgs.Debug, "Login error: %v", err)

			return errors.New("error while logging in. Please try again")
		}
	}

	// write token to config.
	c.conf.Auth = t
	if err := storeConfigToCache(c.conf); err != nil {
		return err
	}

	loggedInMessage(t, false)
	return nil
}

type loginWithAPIKeyArgs struct {
	KeyID string
	Key   string
}

// LoginWithAPIKeyAction is the corresponding Action for `login api-key`.
func LoginWithAPIKeyAction(ctx context.Context, cmd *cli.Command, args loginWithAPIKeyArgs) error {
	c, err := newViamClientInner(ctx, cmd, false)
	if err != nil {
		return err
	}
	if err := c.loginWithAPIKeyAction(ctx, cmd, args); err != nil {
		return err
	}
	// Only `viam login api-key` prints this. ensureLoggedIn also calls loginWithAPIKeyAction to log a
	// profile back in, and printing there would put this line before other commands' output.
	printf(cmd.Root().Writer, "Successfully logged in with api key %q", args.KeyID)
	return nil
}

func (c viamClient) loginWithAPIKeyAction(ctx context.Context, cmd *cli.Command, args loginWithAPIKeyArgs) error {
	key := apiKey{
		KeyID:     args.KeyID,
		KeyCrypto: args.Key,
	}
	c.conf.Auth = &key
	if err := c.ensureLoggedIn(ctx); err != nil {
		return err
	}
	if err := storeConfigToCache(c.conf); err != nil {
		return err
	}
	// test the connection
	if _, err := c.listOrganizations(ctx); err != nil {
		return errors.Wrapf(err, "unable to connect to %q using the provided api key", c.conf.BaseURL)
	}
	return nil
}

// PrintAccessTokenAction is the corresponding Action for 'print-access-token'.
func PrintAccessTokenAction(ctx context.Context, cmd *cli.Command, args emptyArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return c.printAccessTokenAction(cmd)
}

func (c *viamClient) printAccessTokenAction(cmd *cli.Command) error {
	if token, ok := c.conf.Auth.(*token); ok {
		printf(cmd.Root().Writer, token.AccessToken)
	} else {
		return errors.New("not logged in as a user. Cannot print access token. Run \"viam login\" to sign in with your account")
	}
	return nil
}

// LogoutAction is the corresponding Action for 'logout'.
func LogoutAction(ctx context.Context, cmd *cli.Command, args emptyArgs) error {
	// Create basic viam client; no need to check base URL.
	conf, err := ConfigFromCache(cmd)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		conf = &Config{}
	}

	vc := &viamClient{
		c:    cmd,
		conf: conf,
	}
	return vc.logoutAction(cmd)
}

func (c *viamClient) logoutAction(cmd *cli.Command) error {
	auth := c.conf.Auth
	if auth == nil {
		printf(cmd.Root().Writer, "Already logged out")
		return nil
	}
	if err := c.logout(); err != nil {
		return errors.Wrap(err, "could not logout")
	}
	printf(cmd.Root().Writer, "Logged out from %q", auth)
	return nil
}

// WhoAmIAction is the corresponding Action for 'whoami'.
func WhoAmIAction(ctx context.Context, cmd *cli.Command, args emptyArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return c.whoAmIAction(cmd)
}

func (c *viamClient) whoAmIAction(cmd *cli.Command) error {
	auth := c.conf.Auth
	if auth == nil {
		warningf(cmd.Root().Writer, "Not logged in. Run \"login\" command")
		return nil
	}
	printf(cmd.Root().Writer, "%s", auth)
	return nil
}

func (c *viamClient) generateDefaultKeyName() string {
	// Default name is in the form myusername@gmail.com-2009-11-10T23:00:00Z
	// or key-uuid-2009-11-10T23:00:00Z if it was created by a key
	return fmt.Sprintf("%s-%s", c.conf.Auth, time.Now().Format(time.RFC3339))
}

type organizationsAPIKeyCreateArgs struct {
	OrgID string
	Name  string
}

// OrganizationsAPIKeyCreateAction corresponds to `organizations api-key create`.
func OrganizationsAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args organizationsAPIKeyCreateArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return c.organizationsAPIKeyCreateAction(ctx, cmd, args)
}

func (c *viamClient) organizationsAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args organizationsAPIKeyCreateArgs) error {
	var err error
	orgID := args.OrgID
	if orgID == "" {
		return errors.New("must specify an org ID to create an API key for")
	}
	keyName := args.Name
	if keyName == "" {
		keyName = c.generateDefaultKeyName()
		infof(cmd.Root().Writer, "using default key name of %q", keyName)
	}
	resp, err := c.createOrganizationAPIKey(ctx, orgID, keyName)
	if err != nil {
		return err
	}
	infof(cmd.Root().Writer, "Successfully created key:")
	printf(cmd.Root().Writer, "Key ID: %s ", resp.GetId())
	printf(cmd.Root().Writer, "Key Value: %s", resp.GetKey())
	warningf(cmd.Root().Writer, "Keep this key somewhere safe; it has full write access to your organization")
	return nil
}

func (c *viamClient) createOrganizationAPIKey(ctx context.Context, orgID, keyName string) (*apppb.CreateKeyResponse, error) {
	req := &apppb.CreateKeyRequest{
		Authorizations: []*apppb.Authorization{
			{
				AuthorizationType: "role",
				AuthorizationId:   "organization_owner",
				ResourceType:      "organization",
				ResourceId:        orgID,
				IdentityId:        "",
				OrganizationId:    orgID,
				IdentityType:      "api-key",
			},
		},
		Name: keyName,
	}
	return c.client.CreateKey(ctx, req)
}

type locationAPIKeyCreateArgs struct {
	LocationID string
	OrgID      string
	Name       string
}

// LocationAPIKeyCreateAction corresponds to `location api-key create`.
func LocationAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args locationAPIKeyCreateArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	err = c.locationAPIKeyCreateAction(ctx, cmd, args)
	return err
}

func (c *viamClient) locationAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args locationAPIKeyCreateArgs) error {
	locationID := args.LocationID
	orgID := args.OrgID
	keyName := args.Name

	if locationID == "" {
		return errors.New("cannot create an api-key for a location without an ID")
	}

	if keyName == "" {
		keyName = c.generateDefaultKeyName()
		infof(cmd.Root().Writer, "using default key name of %s", keyName)
	}

	req := &apppb.CreateKeyRequest{
		Name: keyName,
		Authorizations: []*apppb.Authorization{
			{
				AuthorizationType: "role",
				AuthorizationId:   "location_owner",
				ResourceType:      "location",
				ResourceId:        locationID,
				OrganizationId:    orgID,
				IdentityType:      "api-key",
				IdentityId:        "",
			},
		},
	}

	key, err := c.client.CreateKey(ctx, req)
	if err != nil {
		if strings.Contains(err.Error(), "multiple orgs") {
			return errors.Errorf("cannot create api-key for location: %s as there are multiple orgs on the location. "+
				"Please re-run the command with the --%s flag set", locationID, generalFlagOrgID)
		}
		return err
	}

	infof(cmd.Root().Writer, "Successfully created key: ")
	printf(cmd.Root().Writer, "Key ID: %s", key.GetId())
	printf(cmd.Root().Writer, "Key Value: %s", key.GetKey())
	warningf(cmd.Root().Writer, "Keep this key somewhere safe; it has full write access to your location")
	return nil
}

type robotAPIKeyCreateArgs struct {
	MachineID string
	Name      string
	OrgID     string
}

// RobotAPIKeyCreateAction corresponds to `machine api-key create`.
func RobotAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args robotAPIKeyCreateArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	err = c.robotAPIKeyCreateAction(ctx, cmd, args)
	return err
}

func (c *viamClient) robotAPIKeyCreateAction(ctx context.Context, cmd *cli.Command, args robotAPIKeyCreateArgs) error {
	robotID := args.MachineID
	keyName := args.Name
	orgID := args.OrgID

	if robotID == "" {
		return errors.New("cannot create an api-key for a machine without an ID")
	}

	if keyName == "" {
		keyName = c.generateDefaultKeyName()
		infof(cmd.Root().Writer, "using default key name of %q", keyName)
	}

	// If we pass in an empty OrgID the CreateAPIKey endpoint
	// will try and tie it to the default org on the location tied to the robot
	// This only works if there is a single org on the robot

	req := &apppb.CreateKeyRequest{
		Name: keyName,
		Authorizations: []*apppb.Authorization{
			{
				AuthorizationType: "role",
				AuthorizationId:   "robot_owner",
				ResourceType:      "robot",
				ResourceId:        robotID,
				OrganizationId:    orgID,
				IdentityType:      "api-key",
				IdentityId:        "",
			},
		},
	}

	key, err := c.client.CreateKey(ctx, req)
	if err != nil {
		if strings.Contains(err.Error(), "multiple orgs") {
			return errors.Errorf("cannot create the machine api-key as there are multiple orgs on the location. "+
				"Please re-run the command with the --%s flag set", generalFlagOrgID)
		}
		return err
	}
	infof(cmd.Root().Writer, "Successfully created key:")
	printf(cmd.Root().Writer, "Key ID: %s", key.GetId())
	printf(cmd.Root().Writer, "Key Value: %s", key.GetKey())
	warningf(cmd.Root().Writer, "Keep this key somewhere safe; it has full write access to your machine")

	return nil
}

type apiKeyDeleteArgs struct {
	KeyID string
}

// APIKeyDeleteAction corresponds to `location api-key delete` and `machine api-key delete`.
func APIKeyDeleteAction(ctx context.Context, cmd *cli.Command, args apiKeyDeleteArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return c.apiKeyDeleteAction(ctx, cmd, args)
}

func (c *viamClient) apiKeyDeleteAction(ctx context.Context, cmd *cli.Command, args apiKeyDeleteArgs) error {
	keyID := args.KeyID
	if keyID == "" {
		return errors.New("cannot delete an api-key without an ID")
	}

	if _, err := c.client.DeleteKey(ctx, &apppb.DeleteKeyRequest{Id: keyID}); err != nil {
		return err
	}

	printf(cmd.Root().Writer, "Successfully deleted key: %s", keyID)
	return nil
}

func (c *viamClient) ensureLoggedInInner(ctx context.Context) error {
	if c.client != nil {
		return nil
	}

	globalArgs, err := getGlobalArgs(c.c)
	if err != nil {
		return err
	}

	conn, err := c.dialApp(ctx)
	if err != nil {
		return err
	}
	c.setAppClients(conn)

	// if there's no default org and we're in a profile, there should only be the one org
	// so we can automatically set that as the default
	if c.conf.DefaultOrg == "" {
		whichProfile, _ := whichProfile(globalArgs)
		if !globalArgs.DisableProfiles && whichProfile != nil {
			orgs, err := c.listOrganizations(ctx)
			if err != nil && !globalArgs.Quiet {
				warningf(c.c.Root().ErrWriter, "no default org set for profile and unable to infer one")
				// this should always be true for now, but might change if/when user level API keys exist
			} else if len(orgs) == 1 {
				if err = c.writeDefaultOrg(ctx, c.c, c.conf, orgs[0].Id); err != nil && !globalArgs.Quiet {
					warningf(c.c.Root().ErrWriter, "unable to set default org for profile %s", *whichProfile)
				}
			}
		}
	}

	return nil
}

// setAppClients points the app service clients at conn.
func (c *viamClient) setAppClients(conn rpc.ClientConn) {
	c.conn = conn
	c.dialedApp = true
	c.client = apppb.NewAppServiceClient(conn)
	c.dataClient = datapb.NewDataServiceClient(conn)
	c.packageClient = packagepb.NewPackageServiceClient(conn)
	c.datasetClient = datasetpb.NewDatasetServiceClient(conn)
	c.datapipelinesClient = datapipelinespb.NewDataPipelinesServiceClient(conn)
	c.mlTrainingClient = mltrainingpb.NewMLTrainingServiceClient(conn)
	c.mlInferenceClient = mlinferencepb.NewMLInferenceServiceClient(conn)
	c.buildClient = buildpb.NewBuildServiceClient(conn)
}

// refreshAuthIfExpired refreshes (and persists) an expired user login, reporting whether new
// authentication material was obtained. Uses the same helper as (*Config).Token/ConnectToApp so
// there is a single refresh path; API-key logins are a no-op. Any refresh error clears cached
// credentials so the next command prompts for re-authentication rather than replaying a broken token.
func (c *viamClient) refreshAuthIfExpired(ctx context.Context) (bool, error) {
	// A prior refresh in this process may have logged us out (e.g. a copy retry after a
	// revoked token). DialOptions dereferences Auth, so report the logout instead of panicking.
	if c.conf.Auth == nil {
		return false, errLoggedOut
	}
	previous, _ := c.conf.Auth.(*token)
	refreshed, err := c.conf.refreshTokenIfExpired(ctx, c.authFlow)
	if err != nil {
		if errors.Is(err, ErrAPIKeyLogin) {
			return false, nil
		}
		if globalArgs, gErr := getGlobalArgs(c.c); gErr == nil {
			debugf(c.c.Root().Writer, globalArgs.Debug, "Token refresh error: %v", err)
		}
		utils.UncheckedError(c.logout())
		if errors.Is(err, errTokenExpired) {
			return false, fmt.Errorf("token expired and cannot be refreshed — %w", errLoggedOut)
		}
		return false, fmt.Errorf("token refresh failed — %w", errLoggedOut)
	}
	return refreshed.AccessToken != previous.AccessToken, nil
}

// dialApp refreshes an expired login and dials app. It runs for every connection made, so a
// re-dial authenticates with current material rather than the material the process started with.
func (c *viamClient) dialApp(ctx context.Context) (rpc.ClientConn, error) {
	// a failed refresh below can log out, which clears Auth; DialOptions would panic on it.
	if c.conf.Auth == nil {
		return nil, errors.New("not logged in: run the following command to login:\n\tviam login")
	}

	if _, err := c.refreshAuthIfExpired(ctx); err != nil {
		return nil, err
	}

	rpcOpts, err := c.conf.DialOptions()
	if err != nil {
		return nil, err
	}

	return rpc.DialDirectGRPC(ctx, c.baseURL.Host, nil, rpcOpts...)
}

func (c *viamClient) ensureLoggedIn(ctx context.Context) error {
	firstPassErr := c.ensureLoggedInInner(ctx)
	// if err is nil we're good, if we have no profile set then trying to login with a profile is meaningless
	if firstPassErr == nil || c.conf.profile == "" {
		return firstPassErr
	}

	// at this point we know that we're using a profile and are not logged in, so let's try logging in
	warningf(c.c.Root().ErrWriter, "Currently logged out with profile %s, attempting to log back in...", c.conf.profile)

	profiles, err := getProfiles()
	if err != nil {
		return multierr.Combine(firstPassErr, err)
	}
	profile, ok := profiles[c.conf.profile]
	if !ok {
		return errors.Errorf("Unable to login: profile %s not found", c.conf.profile)
	}

	args := loginWithAPIKeyArgs{
		Key:   profile.APIKey.KeyCrypto,
		KeyID: profile.APIKey.KeyID,
	}

	// login using the API key associated with the profile
	if err = c.loginWithAPIKeyAction(ctx, c.c, args); err != nil {
		return multierr.Combine(firstPassErr, err)
	}

	// ensure logged in and set clients
	return c.ensureLoggedInInner(ctx)
}

// closeAppConn closes the connection to app. Call it before work that will not touch app for a
// while: the connection otherwise sits idle for the length of a machine session, and app answers
// gRPC's idle keepalive pings with a GOAWAY. Streams open on the connection are torn down. The
// service clients keep pointing at it, so app work that forgets redialApp gets a closed-connection
// error rather than a nil panic.
func (c *viamClient) closeAppConn() {
	if c.conn == nil {
		return
	}
	utils.UncheckedError(c.conn.Close())
	c.conn = nil
}

// redialApp reconnects to app and rebuilds the service clients on the new connection. Call it at
// the top of anything that talks to app and can be reached after a machine dial; it is a no-op
// unless closeAppConn actually closed a connection: a client whose service clients were injected
// rather than dialed has no connection to rebuild.
func (c *viamClient) redialApp(ctx context.Context) error {
	if c.conn != nil || !c.dialedApp {
		return nil
	}
	conn, err := c.dialApp(ctx)
	if err != nil {
		return err
	}
	c.setAppClients(conn)
	return nil
}

// logout logs out the client and clears the config.
func (c *viamClient) logout() error {
	if err := removeConfigFromCache(); err != nil && !os.IsNotExist(err) {
		return err
	}
	c.conf = &Config{}
	return nil
}

func (c *viamClient) prepareDial(
	ctx context.Context,
	orgStr, locStr, robotStr, partStr string,
	debug bool,
) (context.Context, string, []rpc.DialOption, error) {
	if err := c.redialApp(ctx); err != nil {
		return nil, "", nil, err
	}
	if err := c.selectOrganization(ctx, orgStr); err != nil {
		return nil, "", nil, err
	}
	if err := c.selectLocation(ctx, locStr); err != nil {
		return nil, "", nil, err
	}

	part, err := c.robotPart(ctx, c.selectedOrg.Id, c.selectedLoc.Id, robotStr, partStr)
	if err != nil {
		return nil, "", nil, err
	}
	return c.prepareDialInner(ctx, part.Fqdn, debug)
}

func (c *viamClient) prepareDialInner(
	ctx context.Context,
	partFqdn string,
	debug bool,
) (context.Context, string, []rpc.DialOption, error) {
	// The machine dial below also captures the token as static material, so refresh before
	// building its options - a retrying or long-running command can outlive the token's TTL.
	if _, err := c.refreshAuthIfExpired(ctx); err != nil {
		return nil, "", nil, err
	}

	rpcDialer := rpc.NewCachedDialer()
	defer func() {
		utils.UncheckedError(rpcDialer.Close())
	}()
	dialCtx := rpc.ContextWithDialer(ctx, rpcDialer)

	rpcOpts, err := c.conf.DialOptions()
	if err != nil {
		return nil, "", nil, err
	}
	if t, ok := c.conf.Auth.(*token); ok {
		if t.TokenType == tokenTypeUserOAuthToken {
			// TODO(RSDK-12818): mDNS connections cannot handle fusion-auth tokens
			rpcOpts = append(rpcOpts, rpc.WithDialMulticastDNSOptions(rpc.DialMulticastDNSOptions{Disable: true}))
		}
	}

	if debug {
		rpcOpts = append(rpcOpts, rpc.WithDialDebug())
	}

	return dialCtx, partFqdn, rpcOpts, nil
}

func (t *token) isExpired() bool {
	return t.ExpiresAt.Before(time.Now().Add(10 * time.Second))
}

func (t *token) canRefresh() bool {
	return t.RefreshToken != "" && t.TokenURL != "" && t.ClientID != ""
}

func (t *token) dialOpts() rpc.DialOption {
	return rpc.WithStaticAuthenticationMaterial(t.AccessToken)
}

func (t *token) String() string {
	return t.User.Email
}

func (k *apiKey) dialOpts() rpc.DialOption {
	return rpc.WithEntityCredentials(
		k.KeyID,
		rpc.Credentials{
			Type:    "api-key",
			Payload: k.KeyCrypto,
		},
	)
}

func (k *apiKey) String() string {
	return fmt.Sprintf("key-%s", k.KeyID)
}

type userData struct {
	jwt.Claims

	Email   string `json:"email"`
	Subject string `json:"sub"` // userID
}

type tokenErrorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func newCLIAuthFlow(console io.Writer, disableBrowserOpen bool) *authFlow {
	return newCLIAuthFlowWithAuthDomain(prodAuthDomain, prodAudience, prodClientID, console, disableBrowserOpen)
}

func newStgCLIAuthFlow(console io.Writer, disableBrowserOpen bool) *authFlow {
	return newCLIAuthFlowWithAuthDomain(stgAuthDomain, stgAudience, stgClientID, console, disableBrowserOpen)
}

func newCLIAuthFlowWithAuthDomain(authDomain, audience, clientID string, console io.Writer, disableBrowserOpen bool) *authFlow {
	return &authFlow{
		clientID:              clientID,
		scopes:                []string{"email", "openid", "offline_access"},
		audience:              audience,
		oidcDiscoveryEndpoint: fmt.Sprintf("%s%s", authDomain, defaultOpenIDDiscoveryPath),

		disableBrowserOpen: disableBrowserOpen,
		httpClient:         &http.Client{Timeout: time.Minute * 5},
		logger:             logging.NewLogger("cli"),
		console:            console,
	}
}

func (a *authFlow) loginAsUser(ctx context.Context, cmd *cli.Command) (*token, error) {
	discovery, err := a.loadOIDiscoveryEndpoint(ctx)
	if err != nil {
		return nil, errors.Wrapf(err, "failed retrieving discovery endpoint")
	}

	deviceCode, err := a.makeDeviceCodeRequest(ctx, discovery)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to return device code")
	}

	err = a.directUser(deviceCode)
	if err != nil {
		warningf(cmd.Root().ErrWriter, "unable to open the browser to complete the login flow due to %q. "+
			"Please go to the provided URL to log in; you can use the --%s flag to skip this warning in the future",
			err.Error(), loginFlagDisableBrowser)
	}

	token, err := a.waitForUser(ctx, deviceCode, discovery)
	if err != nil {
		return nil, err
	}
	return buildToken(token, discovery.TokenEndPoint, a.clientID)
}

func buildToken(t *tokenResponse, tokenURL, clientID string) (*token, error) {
	userData, err := userDataFromIDToken(t.IDToken)
	if err != nil {
		return nil, err
	}

	return &token{
		TokenType:    tokenTypeUserOAuthToken,
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		IDToken:      t.IDToken,
		ExpiresAt:    time.Now().Add(time.Second * time.Duration(t.ExpiresIn)),
		User:         *userData,
		TokenURL:     tokenURL,
		ClientID:     clientID,
	}, nil
}

func (a *authFlow) makeDeviceCodeRequest(ctx context.Context, discovery *openIDDiscoveryResponse) (*deviceCodeResponse, error) {
	data := url.Values{}
	data.Set("client_id", a.clientID)
	data.Set("audience", a.audience)
	data.Set("scope", strings.Join(a.scopes, " "))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.DeviceAuthorizationEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Add("content-type", "application/x-www-form-urlencoded")
	req.Header.Add("Content-Length", strconv.Itoa(len(data.Encode())))

	//nolint:bodyclose
	res, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer utils.UncheckedErrorFunc(res.Body.Close)

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected response code %d %s", res.StatusCode, body)
	}

	var resp deviceCodeResponse
	err = json.Unmarshal(body, &resp)
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

func (a *authFlow) directUser(code *deviceCodeResponse) error {
	suggestedLoginMethods := ""
	if !a.disableBrowserOpen {
		suggestedLoginMethods = " through the opened browser window or"
	}
	infof(a.console, `You can log into Viam%s by following the URL below.
Ensure the code in the URL matches the one shown in your browser.
  %s`, suggestedLoginMethods, code.VerificationURIComplete)

	if a.disableBrowserOpen {
		return nil
	}

	return openbrowser(code.VerificationURIComplete)
}

func (a *authFlow) waitForUser(ctx context.Context, code *deviceCodeResponse, discovery *openIDDiscoveryResponse) (*tokenResponse, error) {
	ctxWithTimeout, cancel := context.WithTimeout(ctx, time.Duration(code.ExpiresIn*int(time.Second)))
	defer cancel()

	waitInterval := defaultWaitInterval
	for {
		if !utils.SelectContextOrWait(ctxWithTimeout, waitInterval) {
			return nil, fmt.Errorf("timed out getting token after %f seconds", waitInterval.Seconds())
		}

		data := url.Values{}
		data.Set("client_id", a.clientID)
		data.Add("device_code", code.DeviceCode)
		data.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.TokenEndPoint, strings.NewReader(data.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Add("Content-Length", strconv.Itoa(len(data.Encode())))

		//nolint:bodyclose // processTokenResponse() closes it
		res, err := a.httpClient.Do(req)
		if err != nil {
			return nil, err
		}

		resp, err := processTokenResponse(res)
		if err != nil && !errors.Is(err, errAuthorizationPending) {
			return nil, err
		} else if err == nil {
			return resp, nil
		}

		waitInterval = time.Duration(code.Interval * int(time.Second))
	}
}

func (a *authFlow) loadOIDiscoveryEndpoint(ctx context.Context) (*openIDDiscoveryResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.oidcDiscoveryEndpoint, nil)
	if err != nil {
		return nil, err
	}

	//nolint:bodyclose
	res, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer utils.UncheckedErrorFunc(res.Body.Close)

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	resp := openIDDiscoveryResponse{}
	err = json.Unmarshal(body, &resp)
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

func openbrowser(rawURL string) error {
	// The OS openers below hand any scheme to its registered handler, so a non-web
	// scheme here would launch an arbitrary local application.
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.Wrap(err, "cannot open malformed URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.Errorf("refusing to open URL with scheme %q", parsed.Scheme)
	}

	switch runtime.GOOS {
	case "linux":
		//nolint: gosec,noctx
		err = exec.Command("xdg-open", rawURL).Start()
	case osWindows:
		//nolint: gosec,noctx
		err = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	case "darwin":
		//nolint: gosec,noctx
		err = exec.Command("open", rawURL).Start()
	default:
		err = errors.New("unsupported platform")
	}
	return err
}

func userDataFromIDToken(token string) (*userData, error) {
	userData := userData{}
	jwtParser := jwt.NewParser()

	// We assume the ID token returned form the authorization endpoint is going to give
	// us a valid ID Token to get a email from. We already trust the AccessToken returned
	// from the call.
	_, _, err := jwtParser.ParseUnverified(token, &userData)
	if err != nil {
		return nil, err
	}

	if userData.Email == "" {
		return nil, errors.New("missing email in id_token claims")
	}

	if userData.Subject == "" {
		return nil, errors.New("missing sub in id_token claims")
	}

	return &userData, nil
}

func (a *authFlow) refreshToken(ctx context.Context, t *token) (*token, error) {
	data := url.Values{}
	data.Set("client_id", t.ClientID)
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", t.RefreshToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.TokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Add("Content-Length", strconv.Itoa(len(data.Encode())))

	//nolint:bodyclose // processTokenResponse() closes it
	res, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	resp, err := processTokenResponse(res)
	if err != nil {
		return nil, err
	} else if resp == nil {
		return nil, errors.New("expecting new token")
	}

	return buildToken(resp, t.TokenURL, t.ClientID)
}

func processTokenResponse(res *http.Response) (*tokenResponse, error) {
	defer utils.UncheckedErrorFunc(res.Body.Close)

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		resp := tokenErrorResponse{}
		err = json.Unmarshal(body, &resp)
		if err != nil {
			return nil, err
		}

		if resp.Error == "authorization_pending" {
			return nil, errAuthorizationPending
		}

		return nil, fmt.Errorf("%s: %s", resp.Error, resp.ErrorDescription)
	}

	resp := tokenResponse{}
	err = json.Unmarshal(body, &resp)
	if err != nil {
		return nil, err
	}

	if resp.AccessToken == "" {
		return nil, errors.New("missing access_token in response")
	}

	if resp.IDToken == "" {
		return nil, errors.New("missing id_token in response")
	}

	if resp.RefreshToken == "" {
		return nil, errors.New("missing refresh_token in response")
	}

	return &resp, nil
}
