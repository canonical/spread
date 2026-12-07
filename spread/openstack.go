package spread

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	gooseclient "github.com/go-goose/goose/v5/client"
	goosehttp "github.com/go-goose/goose/v5/http"

	"github.com/go-goose/goose/v5/glance"
	"github.com/go-goose/goose/v5/identity"
	"github.com/go-goose/goose/v5/neutron"
	"github.com/go-goose/goose/v5/nova"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/context"
	"gopkg.in/yaml.v2"
)

func OpenStack(p *Project, b *Backend, o *Options) Provider {
	return &openstackProvider{
		project: p,
		backend: b,
		options: o,
	}
}

type glanceImageClient interface {
	ListImagesDetail() ([]glance.ImageDetail, error)
}

type novaComputeClient interface {
	ListFlavors() ([]nova.Entity, error)
	ListAvailabilityZones() ([]nova.AvailabilityZone, error)
	GetServer(serverId string) (*nova.ServerDetail, error)
	ListServersDetail(filter *nova.Filter) ([]nova.ServerDetail, error)
	RunServer(opts nova.RunServerOpts) (*nova.Entity, error)
	DeleteServer(serverId string) error
}

type openstackProvider struct {
	project *Project
	backend *Backend
	options *Options

	region        string
	osClient      gooseclient.Client
	computeClient novaComputeClient
	networkClient *neutron.Client
	imageClient   glanceImageClient

	mu sync.Mutex

	authComplete bool
	authErr      error
}

type openstackServer struct {
	p *openstackProvider
	d openstackServerData

	system  *System
	address string
}

type openstackServerData struct {
	Id       string
	Name     string
	Flavor   string    `json:"machineType"`
	Networks []string  `json:"network"`
	Status   string    `yaml:"-"`
	Created  time.Time `json:"creationTimestamp"`

	Labels map[string]string `yaml:"-"`
}

func (s *openstackServer) String() string {
	if s.system == nil {
		return s.d.Name
	}
	return fmt.Sprintf("%s (%s)", s.system, s.d.Name)
}

func (s *openstackServer) Label() string {
	return s.d.Name
}

func (s *openstackServer) Provider() Provider {
	return s.p
}

func (s *openstackServer) Address() string {
	return s.address
}

func (s *openstackServer) System() *System {
	return s.system
}

func (s *openstackServer) ReuseData() interface{} {
	return &s.d
}

const (
	openstackStaging      = "STAGING"
	openstackProvisioning = "PROVISIONING"
	openstackRunning      = "RUNNING"
	openstackStopping     = "STOPPING"
	openstackStopped      = "STOPPED"
	openstackSuspending   = "SUSPENDING"
	openstackTerminating  = "TERMINATED"

	openstackPending = "PENDING"
	openstackDone    = "DONE"
)

func (p *openstackProvider) Backend() *Backend {
	return p.backend
}

func (p *openstackProvider) Reuse(ctx context.Context, rsystem *ReuseSystem, system *System) (Server, error) {
	s := &openstackServer{
		p:       p,
		address: rsystem.Address,
		system:  system,
	}
	err := rsystem.UnmarshalData(&s.d)
	if err != nil {
		return nil, fmt.Errorf("cannot unmarshal openstack reuse data: %v", err)
	}
	return s, nil
}

func (p *openstackProvider) Allocate(ctx context.Context, system *System) (Server, error) {
	if err := p.checkCredentials(); err != nil {
		return nil, err
	}

	s, err := p.createMachine(ctx, system)
	if err != nil {
		return nil, err
	}

	printf("Allocated %s.", s)
	return s, nil
}

func (s *openstackServer) Discard(ctx context.Context) error {
	return s.p.removeMachine(ctx, s)
}

const openstackCloudInitScript = `
#cloud-config
runcmd:
  - echo root:%s | chpasswd
  - sed -i 's/^\s*#\?\s*\(PermitRootLogin\|PasswordAuthentication\)\>.*/\1 yes/' /etc/ssh/sshd_config
  - test -d /etc/ssh/sshd_config.d && echo 'PermitRootLogin=yes' > /etc/ssh/sshd_config.d/00-spread.conf
  - test -d /etc/ssh/sshd_config.d && echo 'PasswordAuthentication=yes' >> /etc/ssh/sshd_config.d/00-spread.conf
  - pkill -o -HUP sshd || true
  - echo '` + openstackReadyMarker + `' > /dev/ttyS0
`

const openstackReadyMarker = "MACHINE-IS-READY"
const openstackNameLayout = "Jan021504.000000"
const openstackDefaultFlavor = "m1.medium"

var timeNow = time.Now

func openstackName() string {
	return strings.ToLower(strings.Replace(timeNow().UTC().Format(openstackNameLayout), ".", "-", 1))
}

type openstackError struct {
	gooseError error
}

// Error messages triggered by modules are string like:
// line 1...n is a high level description about the error like:
// caused by: <highlevel_cause>
// line n+1 contains the error cause and the error info following the formats:
// caused by: <error_cause> ; error info: <json_data>
// caused by: <error_cause> ; error info: <html_data>
//
// This code will find the *last* "caused by:" line as it generally tells
// the most details.
// TODO: check if the above idea works well in practise, otherwise switch
// to e.g. firstLine
func (e *openstackError) cause(errMsg string) string {
	debugf("Full openstack error message: %v", errMsg)

	causedBy := strings.Split(errMsg, "caused by:")
	if len(causedBy) <= 1 {
		return errMsg
	}
	lastCausedBy := causedBy[len(causedBy)-1]
	firstErrLine := strings.SplitN(lastCausedBy, "\n", 2)[0]
	stripErrPart := strings.SplitN(firstErrLine, "; error info:", 2)[0]
	return strings.TrimSpace(stripErrPart)
}

func (e *openstackError) Error() string {
	msg := e.gooseError.Error()

	causedByErrorMsg := e.cause(msg)
	if causedByErrorMsg != "" {
		return causedByErrorMsg
	}

	return msg
}

func (p *openstackProvider) findFlavor(flavorName string) (*nova.Entity, error) {
	flavors, err := p.computeClient.ListFlavors()
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve flavors list: %v", &openstackError{err})
	}

	for _, f := range flavors {
		if f.Name == flavorName {
			return &f, nil
		}
	}

	return nil, &FatalError{fmt.Errorf("cannot find valid flavor with name %q", flavorName)}
}

func (p *openstackProvider) findFirstNetwork() (*neutron.NetworkV2, error) {
	networks, err := p.networkClient.ListNetworksV2()
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve networks list: %v", &openstackError{err})
	}
	// When there are not networks defined, the first network which is not external
	// is returned (external networks could not be allowed to request)
	for _, net := range networks {
		if !net.External {
			return &net, nil
		}
	}
	return nil, &FatalError{errors.New("cannot find valid network to create floating IP")}
}

func (p *openstackProvider) findNetwork(name string) (*neutron.NetworkV2, error) {
	networks, err := p.networkClient.ListNetworksV2()
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve networks list: %v", &openstackError{err})
	}

	for _, net := range networks {
		if name != "" && name == net.Name {
			return &net, nil
		}
	}
	return nil, &FatalError{fmt.Errorf("cannot find valid network with name %q", name)}
}

func (p *openstackProvider) findImage(imageName string) (*glance.ImageDetail, error) {
	var lastImage glance.ImageDetail
	var lastCreatedDate time.Time

	// TODO: consider using an image cache just like the google backend
	// (https://github.com/canonical/spread/pull/175 needs to be fixed first)
	images, err := p.imageClient.ListImagesDetail()
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve images list: %v", &openstackError{err})
	}

	// In openstack there are no "project" specific images and no
	// concept of a "family" so the lookup is similar but a bit
	// simpler than in the google backend. Google checks for a)
	// exact match, b) family match, c) term match, only (a), (c)
	// are done here as there is no (b) in openstack. If multiple
	// term matches are found the newest image is selected.
	searchTerms := toTerms(imageName)
	// First consider exact matches on name.
	for _, image := range images {
		// First consider exact matches on name.
		if image.Name == imageName {
			// return the image when it matchs exactly with the provided name
			debugf("Name match: %#v matches %#v", imageName, image)
			return &image, nil
		}

		// Otherwise use term matching.
		imageTerms := toTerms(image.Name)
		if containsTerms(imageTerms, searchTerms) {
			debugf("Terms match: %#v matches %#v", imageName, image)
			// Check if the creation date for the current image is after the previous selected one
			currCreatedDate, err := time.Parse(time.RFC3339, image.Created)
			// When the creation date is not set or it cannot be parsed, it is considered as created just now
			if err != nil {
				currCreatedDate = time.Time{}
			}

			// Save the image when either it is the first match or it is newer than the previous match
			if lastImage.Id == "" || currCreatedDate.After(lastCreatedDate) {
				debugf("Newer terms match found: %#v", image)
				lastImage = image
				lastCreatedDate = currCreatedDate
			}
		}
	}

	if lastImage.Id != "" {
		return &lastImage, nil
	}

	return nil, &FatalError{fmt.Errorf("cannot find matching image for %q", imageName)}
}

func (p *openstackProvider) findAvailabilityZone() (*nova.AvailabilityZone, error) {
	zones, err := p.computeClient.ListAvailabilityZones()
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve availability zones: %v", &openstackError{err})
	}

	if len(zones) == 0 {
		return nil, &FatalError{errors.New("cannot find any availability zones")}
	}
	return &zones[0], nil
}

func (p *openstackProvider) findSecurityGroupNames(names []string) ([]nova.SecurityGroupName, error) {
	var secGroupNames []nova.SecurityGroupName

	secGroups, err := p.networkClient.ListSecurityGroupsV2(neutron.ListSecurityGroupsV2Query{})
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve security groups: %v", &openstackError{err})
	}

	if len(secGroups) == 0 {
		return nil, &FatalError{errors.New("cannot find any groups")}
	}

	for _, name := range names {
		found := false
		for _, sg := range secGroups {
			if name == sg.Name {
				found = true
				break
			}
		}
		if !found {
			return nil, &FatalError{fmt.Errorf("cannot find valid group with name %q", name)}
		}
		secGroupNames = append(secGroupNames, nova.SecurityGroupName{Name: name})
	}
	return secGroupNames, nil
}

var openstackProvisionTimeout = 3 * time.Minute
var openstackProvisionRetry = 5 * time.Second

func (p *openstackProvider) waitProvision(ctx context.Context, s *openstackServer) error {
	debugf("Waiting for %s to provision...", s)

	timeout := time.After(openstackProvisionTimeout)
	retry := time.NewTicker(openstackProvisionRetry)
	defer retry.Stop()

	for {
		select {
		case <-timeout:
			return fmt.Errorf("timeout waiting for %s to provision", s)

		case <-retry.C:
			server, err := p.computeClient.GetServer(s.d.Id)
			if err != nil {
				debugf("cannot get server info: %v", &openstackError{err})
				continue
			}
			if server.Status != nova.StatusBuild {
				if server.Status != nova.StatusActive {
					return fmt.Errorf("cannot use server: status is not active but %s", server.Status)
				}
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("cannot wait for %s to provision: interrupted", s)
		}
	}
	panic("unreachable")
}

var openstackServerBootTimeout = 2 * time.Minute
var openstackServerBootRetry = 5 * time.Second

func (p *openstackProvider) waitServerBootSSH(ctx context.Context, s *openstackServer) error {
	config := &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.Password(p.options.Password)},
		Timeout:         10 * time.Second,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}
	addr := s.address
	if !strings.Contains(addr, ":") {
		addr += ":22"
	}

	// Iterate until the ssh connection to the host can be established
	// In openstack the client cannot access to the serial console of the instance
	timeout := time.After(openstackServerBootTimeout)
	retry := time.NewTicker(openstackServerBootRetry)
	defer retry.Stop()

	for {
		select {
		case <-timeout:
			return fmt.Errorf("cannot ssh to the allocated instance: timeout reached")
		case <-retry.C:
			_, err := sshDial("tcp", addr, config)
			if err == nil {
				debugf("Connection to server %s established", s.d.Name)
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("cannot wait for %s to boot: interrupted", s)
		}
	}
}

var openstackSerialOutputTimeout = 30 * time.Second

func (p *openstackProvider) getSerialConsoleOutput(s *openstackServer) (string, error) {
	url := fmt.Sprintf("servers/%s/action", s.d.Id)

	var req struct {
		OsGetSerialConsole struct{} `json:"os-getConsoleOutput"`
	}
	var resp struct {
		Output string `json:"output"`
	}
	requestData := goosehttp.RequestData{ReqValue: req, RespValue: &resp, ExpectedStatus: []int{http.StatusOK}}
	timeout := time.After(openstackSerialOutputTimeout)
	retry := time.NewTicker(openstackServerBootRetry)
	defer retry.Stop()

	for {
		err := p.osClient.SendRequest("POST", "compute", "v2", url, &requestData)
		if err != nil {
			debugf("failed to retrieve the serial console for server %s: %v", s, err)
		}
		if len(resp.Output) > 0 {
			return resp.Output, nil
		}
		select {
		case <-retry.C:
		case <-timeout:
			return "", fmt.Errorf("failed to retrieve the serial console for server %s: timeout reached", s)
		}
	}
}

var openstackSerialConsoleErr = fmt.Errorf("cannot get console output")

func (p *openstackProvider) waitServerBootSerial(ctx context.Context, s *openstackServer) error {
	timeout := time.After(openstackServerBootTimeout)
	relog := time.NewTicker(60 * time.Second)
	defer relog.Stop()
	retry := time.NewTicker(openstackServerBootRetry)
	defer retry.Stop()

	var marker = openstackReadyMarker
	for {
		resp, err := p.getSerialConsoleOutput(s)
		if err != nil {
			return fmt.Errorf("%w: %v", openstackSerialConsoleErr, err)
		}

		if strings.Contains(resp, marker) {
			return nil
		}

		select {
		case <-retry.C:
			debugf("Server %s is taking a while to boot...", s)
		case <-relog.C:
			printf("Server %s is taking a while to boot...", s)
		case <-timeout:
			return fmt.Errorf("cannot find ready marker in console output for %s: timeout reached", s)
		case <-ctx.Done():
			return fmt.Errorf("cannot wait for %s to boot: interrupted", s)
		}
	}
}

func (p *openstackProvider) waitServerBoot(ctx context.Context, s *openstackServer) error {
	printf("Waiting for %s to boot at %s...", s, s.address)
	err := p.waitServerBootSerial(ctx, s)
	if err != nil {
		if !errors.Is(err, openstackSerialConsoleErr) {
			return err
		}
		// It is important to try ssh connection because serial console could
		// be disabled in the nova configuration
		err = p.waitServerBootSSH(ctx, s)
		if err != nil {
			return fmt.Errorf("cannot connect to server %s: %v", s, err)
		}
	}
	return nil
}

func (p *openstackProvider) address(ctx context.Context, s *openstackServer) (string, error) {
	timeout := time.After(30 * time.Second)
	retry := time.NewTicker(5 * time.Second)
	defer retry.Stop()

	for {
		server, err := p.computeClient.GetServer(s.d.Id)
		if err != nil {
			return "", fmt.Errorf("cannot get IP address for OpenStack server %s: %v", s, &openstackError{err})
		}
		// The addresses for a network is map of networks to a list of ip adresses
		// We are configuring just 1 network address for the network
		// To get the address is used the first network

		if len(server.Addresses) > 0 {
			if len(s.d.Networks) > 0 {
				return server.Addresses[s.d.Networks[0]][0].Address, nil
			}
			// When no network selected, the we use the first ip in addresses
			for _, net_val := range server.Addresses {
				if len(net_val[0].Address) > 0 {
					return net_val[0].Address, nil
				}
			}
		}

		select {
		case <-retry.C:
			debugf("Server %s is taking a while to get IP address...", s)
		case <-timeout:
			return "", fmt.Errorf("timeout waiting for OpenStack server %s IP address", s)
		case <-ctx.Done():
			return "", fmt.Errorf("cannot wait for %s IP address: interrupted", s)
		}
	}
}

func (p *openstackProvider) createMachine(ctx context.Context, system *System) (*openstackServer, error) {
	debugf("Creating new openstack server for %s...", system.Name)

	name := openstackName()
	flavorName := openstackDefaultFlavor
	if system.Plan != "" {
		flavorName = system.Plan
	}
	flavor, err := p.findFlavor(flavorName)
	if err != nil {
		return nil, err
	}

	networks := []nova.ServerNetworks{}
	if len(system.Networks) == 0 {
		net, err := p.findFirstNetwork()
		if err != nil {
			return nil, err
		}
		networks = []nova.ServerNetworks{{NetworkId: net.Id}}
	}

	for _, netName := range system.Networks {
		net, err := p.findNetwork(netName)
		if err != nil {
			return nil, err
		}
		networks = append(networks, nova.ServerNetworks{NetworkId: net.Id})
	}

	image, err := p.findImage(system.Image)
	if err != nil {
		return nil, err
	}

	availabilityZone, err := p.findAvailabilityZone()
	if err != nil {
		return nil, err
	}

	// cloud init script
	cloudconfig := fmt.Sprintf(openstackCloudInitScript, p.options.Password)

	// tags to the created instance
	tags := map[string]string{
		"spread":   "true",
		"owner":    strings.ToLower(username()),
		"reuse":    strconv.FormatBool(p.options.Reuse),
		"password": p.options.Password,
	}

	opts := nova.RunServerOpts{
		Name:             name,
		FlavorId:         flavor.Id,
		ImageId:          image.Id,
		AvailabilityZone: availabilityZone.Name,
		Networks:         networks,
		Metadata:         tags,
		UserData:         []byte(cloudconfig),
	}

	if len(system.Groups) > 0 {
		sgNames, err := p.findSecurityGroupNames(system.Groups)
		if err != nil {
			return nil, err
		}
		opts.SecurityGroupNames = sgNames
	}

	server, err := p.computeClient.RunServer(opts)
	if err != nil {
		return nil, fmt.Errorf("cannot create instance: %v", &openstackError{err})
	}

	s := &openstackServer{
		p: p,
		d: openstackServerData{
			Id:       server.Id,
			Name:     name,
			Flavor:   flavor.Name,
			Networks: system.Networks,
			Status:   openstackProvisioning,
			Created:  time.Now(),
		},

		system: system,
	}

	err = p.waitProvision(ctx, s)
	if err == nil {
		s.address, err = p.address(ctx, s)
	}
	if err == nil {
		err = p.waitServerBoot(ctx, s)
	}
	if err != nil {
		if p.removeMachine(ctx, s) != nil {
			return nil, &FatalError{fmt.Errorf("cannot allocate or deallocate (!) new OpenStack server %s: %v", s, err)}
		}
		return nil, &FatalError{fmt.Errorf("cannot allocate new OpenStack server %s: %v", s, err)}
	}

	return s, nil
}

func (p *openstackProvider) list() ([]*openstackServer, error) {
	debug("Listing available openstack instances...")

	filter := nova.NewFilter()
	servers, err := p.computeClient.ListServersDetail(filter)

	if err != nil {
		return nil, fmt.Errorf("cannot list openstack instances: %v", &openstackError{err})
	}

	var instances []*openstackServer
	for _, s := range servers {
		val, ok := s.Metadata["spread"]
		if ok && val == "true" {
			createdTime, err := time.Parse(time.RFC3339, s.Created)
			if err != nil {
				return nil, &FatalError{fmt.Errorf("cannot parse creation date for instances: %v", err)}
			}
			d := openstackServerData{
				Id:      s.Id,
				Name:    s.Name,
				Created: createdTime,
				Labels:  s.Metadata,
			}
			instances = append(instances, &openstackServer{p: p, d: d})
		}
	}
	return instances, nil
}

func (p *openstackProvider) removeMachine(ctx context.Context, s *openstackServer) error {
	err := p.computeClient.DeleteServer(s.d.Id)
	if err != nil {
		return fmt.Errorf("cannot remove openstack instance: %v", &openstackError{err})
	}
	return err
}

func (p *openstackProvider) GarbageCollect() error {
	if err := p.checkCredentials(); err != nil {
		return err
	}

	instances, err := p.list()
	if err != nil {
		return err
	}

	now := time.Now()
	haltTimeout := p.backend.HaltTimeout.Duration

	// Iterate over all the running instances
	for _, s := range instances {
		serverTimeout := haltTimeout
		if value, ok := s.d.Labels["halt-timeout"]; ok {
			d, err := time.ParseDuration(strings.TrimSpace(value))
			if err != nil {
				printf("WARNING: Ignoring bad openstack instances %s halt-timeout label: %q", s, value)
			} else {
				serverTimeout = d
			}
		}

		if serverTimeout == 0 {
			continue
		}

		printf("Checking openstack instance %s...", s)

		runningTime := now.Sub(s.d.Created)
		if runningTime > serverTimeout {
			printf("Server %s exceeds halt-timeout. Shutting it down...", s)
			err := p.removeMachine(context.Background(), s)
			if err != nil {
				printf("WARNING: Cannot garbage collect %s: %v", s, err)
			}
		}
	}

	return nil
}

func (p *openstackProvider) checkCredentials() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.authComplete {
		return p.authErr
	}

	var err error
	if p.computeClient == nil {
		err = p.authenticate()
	}
	if err != nil {
		err = &FatalError{err}
	}

	p.authComplete = true
	p.authErr = err
	return err
}

func (p *openstackProvider) authenticate() error {
	// Credentials come from account/key/location or from a clouds.yaml key.
	auth, err := resolveOpenStackAuth(p.backend.Account, p.backend.Key, p.backend.Location, p.backend.Endpoint)
	if err != nil {
		return err
	}
	endpoint := auth.url

	// Only identity API v3 is currently supported
	identityAPIVersion, err := getIdentityAPIVersion(endpoint)
	if err != nil {
		return fmt.Errorf("cannot obtain the identity API version: %w", err)
	}
	if identityAPIVersion != 3 {
		return errors.New("identity API version not supported")
	}

	// Authenticate using the project credentials.
	creds := &identity.Credentials{
		URL:     endpoint,           // The authentication URL
		Region:  auth.region,        // The OS region
		Version: identityAPIVersion, // The identity API version
	}
	switch auth.mode {
	case identity.AuthApplicationCredentialV3:
		// Application credentials are already scoped to a project.
		creds.ApplicationCredentialID = auth.user
		creds.ApplicationCredentialSecret = auth.secret
	default:
		creds.User = auth.user          // The username to authenticate as
		creds.Secrets = auth.secret     // The authentication secret
		creds.TenantName = auth.project // The OS project name
	}
	authClient := gooseclient.NewClient(creds, auth.mode, nil)
	if err := authClient.Authenticate(); err != nil {
		return fmt.Errorf("cannot authenticate: %v", &openstackError{err})
	}

	p.region = creds.Region
	p.osClient = authClient
	p.computeClient = nova.New(authClient)
	p.networkClient = neutron.New(authClient)
	p.imageClient = glance.New(authClient)

	return nil
}

type openstackIdentityEndpointMediaTypes struct {
	Base string
	Type string
}

type openstackIdentityEndpointVersion struct {
	MediaTypes []openstackIdentityEndpointMediaTypes `json:"media-types"`
}

type openstackIdentityEndpointInfo struct {
	Version openstackIdentityEndpointVersion
}

func getIdentityAPIVersion(endpoint string) (int, error) {
	resp, err := http.Get(endpoint)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("cannot request endpoint information (%s)", resp.Status)
	}

	var info openstackIdentityEndpointInfo
	err = json.NewDecoder(resp.Body).Decode(&info)
	if err != nil {
		return 0, err
	}

	for _, mt := range info.Version.MediaTypes {
		if mt.Type == "application/vnd.openstack.identity-v3+json" {
			return 3, nil
		}
	}

	return 0, errors.New("unsupported API version")
}

// openstackCloudsFile is the subset of the clouds.yaml format that the
// OpenStack backend understands.
type openstackCloudsFile struct {
	Clouds map[string]*openstackCloud `yaml:"clouds"`
}

type openstackCloud struct {
	AuthType   string `yaml:"auth_type"`
	RegionName string `yaml:"region_name"`
	Auth       struct {
		AuthURL                     string `yaml:"auth_url"`
		ProjectName                 string `yaml:"project_name"`
		Username                    string `yaml:"username"`
		Password                    string `yaml:"password"`
		ApplicationCredentialID     string `yaml:"application_credential_id"`
		ApplicationCredentialName   string `yaml:"application_credential_name"`
		ApplicationCredentialSecret string `yaml:"application_credential_secret"`
	} `yaml:"auth"`
}

// openstackAuth holds what is needed to authenticate against Keystone.
type openstackAuth struct {
	mode    identity.AuthMode
	url     string // The Keystone authentication URL.
	user    string // Username (userpass) or application credential ID.
	secret  string // Password (userpass) or application credential secret.
	region  string
	project string // Not used for application credentials.
}

const openstackCloudsPrefix = "clouds:"

// resolveOpenStackAuth returns the authentication details for a backend.
//
// With legacy credentials, account is the username, key is its password,
// location holds project/region, and endpoint is the authentication URL. For
// clouds.yaml credentials, account selects the named cloud entry and all
// other credentials come from that entry.
func resolveOpenStackAuth(account, key, location, endpoint string) (*openstackAuth, error) {
	key = strings.TrimSpace(key)
	inline := strings.HasPrefix(key, openstackCloudsPrefix)

	if inline {
		if err := checkOpenStackCloudsOptions(location, endpoint); err != nil {
			return nil, err
		}
		return resolveOpenStackClouds([]byte(key), account)
	}

	if account != "" {
		// An existing path is a clouds.yaml file, and failing to read it is
		// an error. Anything else is a legacy password.
		if _, err := os.Stat(key); err == nil {
			if err := checkOpenStackCloudsOptions(location, endpoint); err != nil {
				return nil, err
			}
			data, err := os.ReadFile(key)
			if err != nil {
				// Don't mention the key in errors, it may be a password.
				var perr *fs.PathError
				if errors.As(err, &perr) {
					err = perr.Err
				}
				return nil, fmt.Errorf("cannot read clouds.yaml file: %v", err)
			}
			return resolveOpenStackClouds(data, account)
		}
		loc := strings.SplitN(location, "/", 2)
		if len(loc) != 2 {
			return nil, errors.New("cannot obtain project and region from location")
		}
		return &openstackAuth{
			mode: identity.AuthUserPassV3, user: account, secret: key,
			url: endpoint, project: loc[0], region: loc[1],
		}, nil
	}

	if key == "" {
		return nil, errors.New("either account and key, or a clouds.yaml key, must be set")
	}
	if err := checkOpenStackCloudsOptions(location, endpoint); err != nil {
		return nil, err
	}

	data := []byte(key)
	if !inline {
		// Don't mention the key in errors, it may be a password.
		var err error
		data, err = os.ReadFile(key)
		if err != nil {
			var perr *fs.PathError
			if errors.As(err, &perr) {
				err = perr.Err
			}
			return nil, fmt.Errorf("account is not set, so the key must be clouds.yaml content or the path of a readable clouds.yaml file: %v", err)
		}
	}
	return resolveOpenStackClouds(data, account)
}

func checkOpenStackCloudsOptions(location, endpoint string) error {
	if location != "" {
		return errors.New("location cannot be set when using clouds.yaml credentials, use region_name and auth.project_name")
	}
	if endpoint != "" {
		return errors.New("endpoint cannot be set when using clouds.yaml credentials, use auth.auth_url")
	}
	return nil
}

func resolveOpenStackClouds(data []byte, account string) (*openstackAuth, error) {
	var file openstackCloudsFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("cannot parse clouds.yaml credentials: %v", err)
	}
	if len(file.Clouds) == 0 {
		return nil, errors.New("clouds.yaml credentials must define at least one cloud")
	}
	if account == "" {
		if len(file.Clouds) > 1 {
			return nil, fmt.Errorf("clouds.yaml credentials contain %d clouds; account is required to select one", len(file.Clouds))
		}
		// Exactly one entry: pick its name.
		for name := range file.Clouds {
			account = name
		}
	}
	cloud, ok := file.Clouds[account]
	if !ok {
		return nil, fmt.Errorf("clouds.yaml credentials: account %q was not found", account)
	}
	if cloud == nil {
		return nil, errors.New("clouds.yaml credentials: empty cloud entry")
	}
	if cloud.Auth.AuthURL == "" {
		return nil, errors.New("clouds.yaml credentials: auth.auth_url is required")
	}
	if cloud.RegionName == "" {
		return nil, errors.New("clouds.yaml credentials: region_name is required")
	}
	auth := &openstackAuth{
		url:     cloud.Auth.AuthURL,
		region:  cloud.RegionName,
		project: cloud.Auth.ProjectName,
	}

	// Application credentials and user credentials are distinct and must
	// never be mixed: the former are scoped by Keystone, the latter need a
	// project scope.
	switch strings.ToLower(cloud.AuthType) {
	case "v3applicationcredential", "application_credential":
		auth.mode = identity.AuthApplicationCredentialV3
	case "password", "v3password":
		auth.mode = identity.AuthUserPassV3
	case "":
		// Same inference as openstacksdk: application credential
		// fields select that auth type, otherwise use a password.
		if cloud.Auth.ApplicationCredentialID != "" || cloud.Auth.ApplicationCredentialName != "" {
			auth.mode = identity.AuthApplicationCredentialV3
		} else {
			auth.mode = identity.AuthUserPassV3
		}
	default:
		return nil, fmt.Errorf("clouds.yaml credentials: unsupported auth_type %q", cloud.AuthType)
	}

	switch auth.mode {
	case identity.AuthApplicationCredentialV3:
		if cloud.Auth.ApplicationCredentialName != "" && cloud.Auth.ApplicationCredentialID == "" {
			return nil, errors.New("clouds.yaml credentials: application_credential_name is not supported, use application_credential_id")
		}
		if cloud.Auth.ApplicationCredentialID == "" || cloud.Auth.ApplicationCredentialSecret == "" {
			return nil, errors.New("clouds.yaml credentials: application credential authentication requires application_credential_id and application_credential_secret")
		}
		if cloud.Auth.Username != "" || cloud.Auth.Password != "" {
			return nil, errors.New("clouds.yaml credentials: username/password cannot be combined with application credentials")
		}
		auth.user = cloud.Auth.ApplicationCredentialID
		auth.secret = cloud.Auth.ApplicationCredentialSecret
	default:
		if cloud.Auth.Username == "" || cloud.Auth.Password == "" {
			return nil, errors.New("clouds.yaml credentials: password authentication requires username and password")
		}
		if cloud.Auth.ApplicationCredentialID != "" || cloud.Auth.ApplicationCredentialSecret != "" {
			return nil, errors.New("clouds.yaml credentials: application credentials cannot be combined with username/password")
		}
		if cloud.Auth.ProjectName == "" {
			return nil, errors.New("clouds.yaml credentials: password authentication requires auth.project_name")
		}
		auth.user = cloud.Auth.Username
		auth.secret = cloud.Auth.Password
	}
	return auth, nil
}
