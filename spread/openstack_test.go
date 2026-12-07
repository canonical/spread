package spread_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-goose/goose/v5/glance"
	goosehttp "github.com/go-goose/goose/v5/http"
	"github.com/go-goose/goose/v5/nova"
	"golang.org/x/crypto/ssh"

	"github.com/canonical/spread/spread"

	. "gopkg.in/check.v1"
)

func newOpenStack() spread.Provider {
	prj := &spread.Project{}
	b := &spread.Backend{}
	opts := &spread.Options{}

	return spread.OpenStack(prj, b, opts)
}

type openstackSuite struct{}

var _ = Suite(&openstackSuite{})

func (s *openstackSuite) TestTrivial(c *C) {
	o := newOpenStack()
	c.Check(o, NotNil)
}

func (s *openstackSuite) TestOpenStackName(c *C) {
	restore := spread.FakeTimeNow(func() time.Time {
		return time.Date(2007, 8, 22, 11, 59, 58, 987654321, time.UTC)
	})
	defer restore()

	name := spread.OpenStackName()
	c.Check(name, Equals, "aug221159-987654")
}

var opstErr1 = errors.New(`caused by: requesting token failed
caused by: Resource at https://keystone.bos01.canonistack.canonical.com:5000/v3/tokens not found
caused by: request (https://keystone.bos01.canonistack.canonical.com:5000/v3/tokens) returned unexpected status: 404; error info: <!DOCTYPE HTML PUBLIC "-//W3C//DTD HTML 3.2 Final//EN">
<title>404 Not Found</title>
<h1>Not Found</h1>
<p>The requested URL was not found on the server.  If you entered the URL manually please check your spelling and try again.</p>`)

var opstErr2 = errors.New(`caused by: requesting token failed
caused by: request (https://keystone.bos01.canonistack.canonical.com:5000/v3/tokens) returned unexpected status: 503; error info: <!DOCTYPE HTML PUBLIC "-//IETF//DTD HTML 2.0//EN">
<html><head>
<title>503 Service Unavailable</title>
</head><body>
<h1>Service Unavailable</h1>
<p>The server is temporarily unable to service your
request due to maintenance downtime or capacity
problems. Please try again later.</p>
<hr>
<address>Apache/2.4.29 (Ubuntu) Server at 10.48.7.10 Port 5000</address>
</body></html>`)

func (s *openstackSuite) TestOpenStackError(c *C) {
	err1 := spread.NewOpenStackError(opstErr1)
	c.Check(err1.Error(), Equals, `request (https://keystone.bos01.canonistack.canonical.com:5000/v3/tokens) returned unexpected status: 404`)

	err2 := spread.NewOpenStackError(opstErr2)
	c.Check(err2.Error(), Equals, `request (https://keystone.bos01.canonistack.canonical.com:5000/v3/tokens) returned unexpected status: 503`)

	err3 := spread.NewOpenStackError(errors.New("other error"))
	c.Check(err3.Error(), Equals, `other error`)
}

type fakeGlanceImageClient struct {
	res []glance.ImageDetail
	err error
}

func (ic *fakeGlanceImageClient) ListImagesDetail() ([]glance.ImageDetail, error) {
	return ic.res, ic.err
}

type fakeNovaComputeClient struct {
	listFlavors           func() ([]nova.Entity, error)
	listAvailabilityZones func() ([]nova.AvailabilityZone, error)
	getServer             func(serverId string) (*nova.ServerDetail, error)
	listServersDetail     func(filter *nova.Filter) ([]nova.ServerDetail, error)
	runServer             func(opts nova.RunServerOpts) (*nova.Entity, error)
	deleteServer          func(serverId string) error
}

func (cc *fakeNovaComputeClient) ListFlavors() ([]nova.Entity, error) {
	return cc.listFlavors()
}

func (cc *fakeNovaComputeClient) ListAvailabilityZones() ([]nova.AvailabilityZone, error) {
	return cc.listAvailabilityZones()
}

func (cc *fakeNovaComputeClient) GetServer(serverId string) (*nova.ServerDetail, error) {
	return cc.getServer(serverId)
}

func (cc *fakeNovaComputeClient) ListServersDetail(filter *nova.Filter) ([]nova.ServerDetail, error) {
	return cc.listServersDetail(filter)
}

func (cc *fakeNovaComputeClient) RunServer(opts nova.RunServerOpts) (*nova.Entity, error) {
	return cc.runServer(opts)
}

func (cc *fakeNovaComputeClient) DeleteServer(serverId string) error {
	return cc.deleteServer(serverId)
}

type fakeOsClientRequest struct {
	method      string
	svcType     string
	svcVersion  string
	url         string
	requestData *goosehttp.RequestData
}

type fakeOsClient struct {
	requests []fakeOsClientRequest
	response func() interface{}
	err      error
}

func (osc *fakeOsClient) SendRequest(method string, svcType string, svcVersion string, url string, requestData *goosehttp.RequestData) error {
	osc.requests = append(osc.requests, fakeOsClientRequest{
		method:      method,
		svcType:     svcType,
		svcVersion:  svcVersion,
		url:         url,
		requestData: requestData,
	})
	if osc.response != nil {
		rawResp, err := json.Marshal(osc.response())
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rawResp, requestData.RespValue); err != nil {
			return err
		}
	}
	return osc.err
}

func (osc *fakeOsClient) MakeServiceURL(serviceType, apiVersion string, parts []string) (string, error) {
	return "", fmt.Errorf("not implemented")
}

type openstackFindImageSuite struct {
	opst spread.Provider

	fakeImageClient   *fakeGlanceImageClient
	fakeComputeClient *fakeNovaComputeClient
	fakeOsClient      *fakeOsClient
}

var _ = Suite(&openstackFindImageSuite{})

func (s *openstackFindImageSuite) SetUpTest(c *C) {
	s.opst = newOpenStack()
	c.Assert(s.opst, NotNil)
	s.fakeImageClient = &fakeGlanceImageClient{}
	s.fakeComputeClient = &fakeNovaComputeClient{}
	s.fakeOsClient = &fakeOsClient{}

	spread.FakeOpenStackImageClient(s.opst, s.fakeImageClient)
	spread.FakeOpenStackComputeClient(s.opst, s.fakeComputeClient)
	spread.FakeOpenStackGooseClient(s.opst, s.fakeOsClient)
}

func (s *openstackFindImageSuite) TestOpenStackFindImageNotFound(c *C) {
	s.fakeImageClient.res = []glance.ImageDetail{
		{Name: "unreleated"},
	}

	_, err := spread.OpenStackFindImage(s.opst, "ubuntu-22.04-64")
	c.Check(err, ErrorMatches, `cannot find matching image for "ubuntu-22.04-64"`)
}

func (s *openstackFindImageSuite) TestOpenStackFindImageErrors(c *C) {
	s.fakeImageClient.err = fmt.Errorf("boom")

	_, err := spread.OpenStackFindImage(s.opst, "ubuntu-22.04-64")
	c.Check(err, ErrorMatches, `cannot retrieve images list: boom`)
}

func uuid() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	if err != nil {
		panic(err)
	}
	return string(b)
}

var fakeImageDetailsDateRegex = regexp.MustCompile(`.*-([0-9]+)-.*`)

func makeGlanceImageDetails(imgs []string) []glance.ImageDetail {
	out := make([]glance.ImageDetail, len(imgs))
	for i, name := range imgs {
		var created string

		id := uuid()
		match := fakeImageDetailsDateRegex.FindStringSubmatch(name)
		if match != nil {
			if t, err := time.Parse("20060102", match[1]); err == nil {
				created = t.Format(time.RFC3339)
			}
		}
		out[i] = glance.ImageDetail{Id: id, Name: name, Created: created}
	}
	return out
}

var fakeOpenStackImageListMadeUp = []string{
	"ubuntu-22.04",
	"ubuntu-20.04",
	"fedora-38",
}

type openstackFindImageTest struct {
	imageName       string
	availableImages []string
	expectFind      bool
}

var openstackFindImageTests = []openstackFindImageTest{{
	imageName:       "ubuntu-14.04",
	availableImages: fakeOpenStackImageListMadeUp,
	expectFind:      false,
}, {
	imageName:       "ubuntu-22.04",
	availableImages: fakeOpenStackImageListMadeUp,
	expectFind:      true,
}}

func (s *openstackFindImageSuite) TestOpenStackFindImage(c *C) {
	for _, tc := range openstackFindImageTests {
		s.fakeImageClient.res = makeGlanceImageDetails(tc.availableImages)
		idt, err := spread.OpenStackFindImage(s.opst, tc.imageName)
		if tc.expectFind {
			c.Check(err, IsNil, Commentf("%s", tc))
			c.Check(idt.Name, Equals, tc.imageName)
		} else {

			c.Check(err, ErrorMatches, fmt.Sprintf(`cannot find matching image for %q`, tc.imageName), Commentf("%s", tc))
		}
	}
}

var fakeOpenStackImageList = []string{
	// from real "openstack image list" output but put here unordered
	"auto-sync/ubuntu-bionic-18.04-amd64-server-20210928-disk1.img",
	"auto-sync/ubuntu-bionic-18.04-amd64-server-20230530-disk1.img",
	"auto-sync/ubuntu-bionic-18.04-amd64-server-20210614-disk1.img",
	// made-up: contains search
	"auto-sync/ubuntu-22.04-something",
	// made-up
	"fedora-35",
	"tumbleweed-1",
}

type openstackFindImageComplexTest struct {
	imageName         string
	availableImages   []string
	expectedImageName string
}

var openstackFindImageComplexTests = []openstackFindImageComplexTest{{
	// trivial
	imageName:         "fedora-35",
	availableImages:   fakeOpenStackImageList,
	expectedImageName: "fedora-35",
}, {
	// simple string match of name
	imageName:         "ubuntu-22.04",
	availableImages:   fakeOpenStackImageList,
	expectedImageName: "auto-sync/ubuntu-22.04-something",
}, {
	// complex sorting based on date of the images
	imageName:         "ubuntu-bionic-18.04-amd64",
	availableImages:   fakeOpenStackImageList,
	expectedImageName: "auto-sync/ubuntu-bionic-18.04-amd64-server-20230530-disk1.img",
}, {
	// term matching is more flexible than simple substring matching
	imageName:         "ubuntu-18.04-server",
	availableImages:   fakeOpenStackImageList,
	expectedImageName: "auto-sync/ubuntu-bionic-18.04-amd64-server-20230530-disk1.img",
}}

func (s *openstackFindImageSuite) TestOpenStackFindImageComplex(c *C) {
	for _, tc := range openstackFindImageComplexTests {
		s.fakeImageClient.res = makeGlanceImageDetails(tc.availableImages)
		idt, err := spread.OpenStackFindImage(s.opst, tc.imageName)
		if tc.expectedImageName != "" {
			c.Check(err, IsNil, Commentf("%s", tc))
			c.Check(idt.Name, Equals, tc.expectedImageName)
		} else {

			c.Check(err, ErrorMatches, `cannot find matching image for `+tc.imageName, Commentf("%s", tc))
		}
	}
}

func (s *openstackFindImageSuite) TestOpenStackWaitProvisionHappy(c *C) {
	count := 0
	s.fakeComputeClient.getServer = func(serverId string) (*nova.ServerDetail, error) {
		count++
		c.Check(serverId, Equals, "test-id")
		switch count {
		case 1:
			server := nova.ServerDetail{
				Id:     serverId,
				Status: nova.StatusBuild,
			}
			return &server, nil
		case 2:
			server := nova.ServerDetail{
				Id:     serverId,
				Status: nova.StatusActive,
			}
			return &server, nil
		}
		c.Fatalf("should not reach here")
		return nil, nil
	}

	restore := spread.FakeOpenStackProvisionTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()

	err := spread.OpenStackWaitProvision(s.opst, context.TODO(), "test-id", "")
	c.Check(err, IsNil)
	c.Check(count, Equals, 2)
}

func (s *openstackFindImageSuite) TestOpenStackWaitProvisionBadStatus(c *C) {
	count := 0
	s.fakeComputeClient.getServer = func(serverId string) (*nova.ServerDetail, error) {
		count++
		c.Check(serverId, Equals, "test-id")
		switch count {
		case 1:
			server := nova.ServerDetail{
				Id:     serverId,
				Status: nova.StatusError,
			}
			return &server, nil
		}
		return nil, nil
	}

	restore := spread.FakeOpenStackProvisionTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()

	err := spread.OpenStackWaitProvision(s.opst, context.TODO(), "test-id", "")
	c.Check(err, ErrorMatches, "cannot use server: status is not active but ERROR")
	c.Check(count, Equals, 1)
}

func (s *openstackFindImageSuite) TestOpenStackWaitProvisionTimeout(c *C) {
	s.fakeComputeClient.getServer = func(serverId string) (*nova.ServerDetail, error) {
		return &nova.ServerDetail{Status: nova.StatusBuild}, nil
	}

	restore := spread.FakeOpenStackProvisionTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()

	err := spread.OpenStackWaitProvision(s.opst, context.TODO(), "", "test-server")
	c.Check(err, ErrorMatches, "timeout waiting for test-server to provision")
}

func (s *openstackFindImageSuite) TestOpenStackWaitServerBootSerialHappy(c *C) {
	restore := spread.FakeOpenStackServerBootTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()
	restore = spread.FakeOpenStackSerialOutputTimeout(50 * time.Millisecond)
	defer restore()

	var called int
	s.fakeOsClient.response = func() interface{} {
		called++
		switch called {
		case 1:
			return map[string]string{
				"output": "not-marker",
			}
		default:
			return map[string]string{
				"output": "MACHINE-IS-READY",
			}
		}
	}

	err := spread.OpenStackWaitServerBoot(s.opst, context.TODO(), "test-id", "", []string{"net-1"})
	c.Check(err, IsNil)
	c.Check(called, Equals, 2)
}

func (s *openstackFindImageSuite) TestOpenStackWaitServerBootSerialTimeout(c *C) {
	restore := spread.FakeOpenStackServerBootTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()
	restore = spread.FakeOpenStackSerialOutputTimeout(50 * time.Millisecond)
	defer restore()

	s.fakeOsClient.response = func() interface{} {
		return map[string]string{
			"output": "not-marker",
		}
	}

	err := spread.OpenStackWaitServerBoot(s.opst, context.TODO(), "test-id", "test-server", []string{"net-1"})
	c.Check(err, ErrorMatches, "cannot find ready marker in console output for test-server: timeout reached")
}

func (s *openstackFindImageSuite) TestOpenStackWaitServerBootSSHHappy(c *C) {
	count := 0
	spread.FakeSshDial(func(network, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
		count++
		switch count {
		case 1:
			return nil, errors.New("connection error")
		case 2:
			return &ssh.Client{}, nil
		}
		c.Fatalf("should not reach here")
		return nil, nil
	})

	restore := spread.FakeOpenStackServerBootTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()
	restore = spread.FakeOpenStackSerialOutputTimeout(50 * time.Millisecond)
	defer restore()

	// force fallback to SSH
	s.fakeOsClient.err = fmt.Errorf("serial not supported")

	err := spread.OpenStackWaitServerBoot(s.opst, context.TODO(), "test-id", "", []string{"net-1"})
	c.Check(err, IsNil)
	c.Check(count, Equals, 2)
}

func (s *openstackFindImageSuite) TestOpenStackWaitServerBootSSHTimeout(c *C) {
	spread.FakeSshDial(func(network, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
		return nil, errors.New("connection error")
	})

	restore := spread.FakeOpenStackServerBootTimeout(100*time.Millisecond, time.Nanosecond)
	defer restore()
	restore = spread.FakeOpenStackSerialOutputTimeout(50 * time.Millisecond)
	defer restore()

	// force fallback to SSH
	s.fakeOsClient.err = fmt.Errorf("serial not supported")

	err := spread.OpenStackWaitServerBoot(s.opst, context.TODO(), "test-id", "test-server", []string{"net-1"})
	c.Check(err, ErrorMatches, "cannot connect to server test-server: cannot ssh to the allocated instance: timeout reached")
}

const appCredClouds = `
clouds:
  openstack:
    auth_type: v3applicationcredential
    region_name: r1
    auth:
      auth_url: https://keystone:5000/v3
      application_credential_id: appid
      application_credential_secret: appsecret
`

const userPassClouds = `
clouds:
  openstack:
    auth_type: password
    region_name: r1
    auth:
      auth_url: https://keystone:5000/v3
      project_name: proj
      username: bob
      password: hunter2
`

func (s *openstackSuite) TestResolveAuthLegacy(c *C) {
	auth, err := spread.OpenStackResolveAuth("user", "password", "proj/r1", "https://k:5000/v3")
	c.Assert(err, IsNil)
	c.Check(*auth, Equals, spread.OpenStackAuth{User: "user", Secret: "password", URL: "https://k:5000/v3", Project: "proj", Region: "r1"})

	_, err = spread.OpenStackResolveAuth("user", "password", "nolocation", "")
	c.Check(err, ErrorMatches, "cannot obtain project and region from location")
}

func (s *openstackSuite) TestResolveAuthCloudsFromFileWithAccount(c *C) {
	path := c.MkDir() + "/clouds.yaml"
	c.Assert(os.WriteFile(path, []byte(userPassClouds), 0600), IsNil)
	auth, err := spread.OpenStackResolveAuth("openstack", path, "", "")
	c.Assert(err, IsNil)
	c.Check(auth.Secret, Equals, "hunter2")
}

func (s *openstackSuite) TestResolveAuthCloudsFileWithAccountUnreadable(c *C) {
	dir := c.MkDir()
	_, err := spread.OpenStackResolveAuth("openstack", dir, "", "")
	c.Check(err, ErrorMatches, "cannot read clouds.yaml file: .*")

	if os.Getuid() != 0 {
		path := dir + "/clouds.yaml"
		c.Assert(os.WriteFile(path, []byte(userPassClouds), 0000), IsNil)
		_, err = spread.OpenStackResolveAuth("openstack", path, "", "")
		c.Check(err, ErrorMatches, "cannot read clouds.yaml file: permission denied")
		c.Check(strings.Contains(err.Error(), path), Equals, false)
	}
}

func (s *openstackSuite) TestResolveAuthCloudsAppCred(c *C) {
	auth, err := spread.OpenStackResolveAuth("", appCredClouds, "", "")
	c.Assert(err, IsNil)
	c.Check(*auth, Equals, spread.OpenStackAuth{
		AppCred: true, User: "appid", Secret: "appsecret",
		URL: "https://keystone:5000/v3", Region: "r1",
	})
}

func (s *openstackSuite) TestResolveAuthCloudsUserPass(c *C) {
	auth, err := spread.OpenStackResolveAuth("", userPassClouds, "", "")
	c.Assert(err, IsNil)
	c.Check(*auth, Equals, spread.OpenStackAuth{
		User: "bob", Secret: "hunter2", URL: "https://keystone:5000/v3",
		Region: "r1", Project: "proj",
	})
}

func (s *openstackSuite) TestResolveAuthCloudsAccountSelectsEntry(c *C) {
	key := `
clouds:
  first:
    region_name: r1
    auth:
      auth_url: https://first:5000/v3
      project_name: proj
      username: bob
      password: first-password
  second:
    region_name: r2
    auth:
      auth_url: https://second:5000/v3
      project_name: proj
      username: bob
      password: second-password
`
	auth, err := spread.OpenStackResolveAuth("second", key, "", "")
	c.Assert(err, IsNil)
	c.Check(auth.URL, Equals, "https://second:5000/v3")
	c.Check(auth.Region, Equals, "r2")
	c.Check(auth.Secret, Equals, "second-password")
}

func (s *openstackSuite) TestResolveAuthCloudsFromFile(c *C) {
	path := c.MkDir() + "/clouds.yaml"
	c.Assert(os.WriteFile(path, []byte("# comment\n"+appCredClouds), 0600), IsNil)
	auth, err := spread.OpenStackResolveAuth("", path, "", "")
	c.Assert(err, IsNil)
	c.Check(auth.AppCred, Equals, true)
	c.Check(auth.User, Equals, "appid")
}

func (s *openstackSuite) TestResolveAuthCloudsInferredAppCred(c *C) {
	key := `
clouds:
  c:
    region_name: r1
    auth:
      auth_url: https://keystone:5000/v3
      application_credential_id: appid
      application_credential_secret: appsecret
`
	auth, err := spread.OpenStackResolveAuth("", key, "", "")
	c.Assert(err, IsNil)
	c.Check(auth.AppCred, Equals, true)
}

func (s *openstackSuite) TestResolveAuthMissingFileDoesNotLeakKey(c *C) {
	_, err := spread.OpenStackResolveAuth("", "s3cret-password", "", "")
	c.Assert(err, NotNil)
	c.Check(err, ErrorMatches, "account is not set, so the key must be.*")
	c.Check(strings.Contains(err.Error(), "s3cret-password"), Equals, false)
}

func (s *openstackSuite) TestResolveAuthErrors(c *C) {
	// cloud builds a one-cloud clouds.yaml with the given extra lines.
	cloud := func(extra string) string {
		return "clouds:\n  a:\n    region_name: r\n" + extra
	}
	const url = "      auth_url: https://k:5000/v3\n"
	type test struct{ account, key, location, endpoint, err string }
	tests := []test{
		{key: "", err: `either account and key.*`},
		{account: "missing", key: appCredClouds, err: `.*account "missing" was not found`},
		{key: appCredClouds, location: "proj/r1", err: `location cannot be set.*`},
		{key: appCredClouds, endpoint: "https://k:5000/v3", err: `endpoint cannot be set.*use auth.auth_url`},
		{key: "clouds: [unclosed", err: `cannot parse clouds.yaml credentials.*`},
		{key: "clouds:\n", err: `.*must define at least one cloud`},
		{key: "clouds:\n  a: {region_name: r}\n  b: {region_name: r}\n", err: `clouds\.yaml credentials contain 2 clouds; account is required to select one`},
		{account: "missing", key: "clouds:\n  a: {region_name: r}\n  b: {region_name: r}\n", err: `.*account "missing" was not found`},
		{key: cloud("    auth:\n" + "      username: u\n"), err: `.*auth.auth_url is required`},
		{key: "clouds:\n  a:\n    auth:\n" + url, err: `.*region_name is required`},
		{key: cloud("    auth_type: v3applicationcredential\n    auth:\n" + url + "      application_credential_id: a\n"),
			err: `.*requires application_credential_id and application_credential_secret`},
		{key: cloud("    auth_type: v3applicationcredential\n    auth:\n" + url + "      application_credential_id: a\n      application_credential_secret: b\n      username: u\n"),
			err: `.*cannot be combined with application credentials`},
		{key: cloud("    auth_type: password\n    auth:\n" + url + "      username: u\n      password: p\n      project_name: x\n      application_credential_id: a\n"),
			err: `.*cannot be combined with username/password`},
		{key: cloud("    auth_type: password\n    auth:\n" + url + "      username: u\n"),
			err: `.*requires username and password`},
		{key: cloud("    auth_type: password\n    auth:\n" + url + "      username: u\n      password: p\n"),
			err: `.*requires auth.project_name`},
		{key: cloud("    auth_type: token\n    auth:\n" + url), err: `.*unsupported auth_type "token"`},
		{key: cloud("    auth:\n" + url + "      application_credential_name: n\n      application_credential_secret: s\n"),
			err: `.*application_credential_name is not supported.*`},
	}
	for _, t := range tests {
		_, err := spread.OpenStackResolveAuth(t.account, t.key, t.location, t.endpoint)
		c.Check(err, ErrorMatches, t.err, Commentf("key: %q", t.key))
	}
}
