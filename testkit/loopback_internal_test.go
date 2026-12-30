package testkit

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
)

func fakeDocker(t *testing.T, local bool, err error) {
	saved := localDocker
	t.Cleanup(func() { localDocker = saved })
	localDocker = func(context.Context) (bool, error) { return local, err }
}

func request(ports ...string) *testcontainers.GenericContainerRequest {
	return &testcontainers.GenericContainerRequest{ContainerRequest: testcontainers.ContainerRequest{ExposedPorts: ports}}
}

// Without ExposedPorts, testcontainers publishes the image's ports on every
// interface, past loopback: refuse it. A port spec it cannot read too.
func TestLoopbackBadPorts(t *testing.T) {
	fakeDocker(t, true, nil)
	for _, req := range []*testcontainers.GenericContainerRequest{request(), request("0.0.0.0::6379/tcp")} {
		if err := loopback(context.Background())(req); err == nil {
			t.Errorf("%v: no error", req.ExposedPorts)
		}
	}
}

// When testkit cannot tell where Docker publishes, it fails rather than
// publish on every interface.
func TestLoopbackDockerError(t *testing.T) {
	fakeDocker(t, false, errors.New("no Docker"))
	req := request("6379/tcp")
	if err := loopback(context.Background())(req); err == nil || req.HostConfigModifier != nil {
		t.Errorf("err %v, modifier set %v", err, req.HostConfigModifier != nil)
	}
}

// A Docker not on a local socket keeps its default: binding to loopback
// would put the ports out of the tests' reach.
func TestLoopbackNotLocal(t *testing.T) {
	fakeDocker(t, false, nil)
	req := request("6379/tcp")
	if err := loopback(context.Background())(req); err != nil || req.HostConfigModifier != nil {
		t.Errorf("err %v, modifier set %v", err, req.HostConfigModifier != nil)
	}
}

// Every port exposed when the container is created, by options after
// loopback too, is published on 127.0.0.1; the request's host settings and
// an earlier modifier still apply, as they are when the container is created.
func TestLoopbackAtCreate(t *testing.T) {
	fakeDocker(t, true, nil)
	req := request("6379/tcp")
	if err := loopback(context.Background())(req); err != nil {
		t.Fatal(err)
	}
	req.ExposedPorts = append(req.ExposedPorts, "9187/tcp")
	req.ShmSize, req.Binds = 1<<20, []string{"/a:/b"}
	hc := &container.HostConfig{}
	req.HostConfigModifier(hc)
	for _, p := range []string{"6379/tcp", "9187/tcp"} {
		if b := hc.PortBindings[network.MustParsePort(p)]; len(b) != 1 || b[0].HostIP.String() != "127.0.0.1" {
			t.Errorf("%s: %v", p, b)
		}
	}
	if hc.ShmSize != 1<<20 || len(hc.Binds) != 1 {
		t.Errorf("ShmSize %d, Binds %v", hc.ShmSize, hc.Binds)
	}

	req = request("6379/tcp")
	req.HostConfigModifier = func(hc *container.HostConfig) { hc.Privileged = true }
	if err := loopback(context.Background())(req); err != nil {
		t.Fatal(err)
	}
	hc = &container.HostConfig{}
	req.HostConfigModifier(hc)
	if !hc.Privileged || len(hc.PortBindings) != 1 {
		t.Errorf("earlier modifier lost: %+v", hc)
	}
}

// TESTCONTAINERS_HOST_OVERRIDE says where the tests reach the ports: not a
// local Docker, whatever the socket.
func TestLocalDockerOverride(t *testing.T) {
	t.Setenv("TESTCONTAINERS_HOST_OVERRIDE", "localhost")
	if local, err := localDocker(context.Background()); local || err != nil {
		t.Errorf("local %v, err %v", local, err)
	}
}
