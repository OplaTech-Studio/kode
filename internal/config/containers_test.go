package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestContainerSocketsOfTheUser(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"DOCKER_HOST", "CONTAINER_HOST", "BUILDKIT_HOST", "CONTAINERD_ADDRESS", "DOCKER_CONFIG"} {
		t.Setenv(name, "")
	}
	context := func(docker, name, meta string) {
		t.Helper()
		dir := filepath.Join(docker, "contexts", "meta", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when string, want ...string) {
		t.Helper()
		if got := ContainerSockets(home); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	expect("nothing is set")

	docker := filepath.Join(home, ".docker")
	context(docker, "a1", `{"Name": "vm", "Metadata": {}, "Endpoints": {"docker": {"Host": "unix:///vm/docker.sock", "SkipTLSVerify": false}}}`)
	context(docker, "b2", `{"Name": "far", "Endpoints": {"docker": {"Host": "ssh://me@example.com"}}}`)
	context(docker, "c3", `{"Name": `)
	expect("contexts of docker", "/vm/docker.sock")

	t.Setenv("DOCKER_HOST", "unix:///own/docker.sock")
	t.Setenv("CONTAINER_HOST", "unix:///own/podman.sock")
	t.Setenv("BUILDKIT_HOST", "tcp://127.0.0.1:1234")
	t.Setenv("CONTAINERD_ADDRESS", "/own/containerd.sock")
	expect("variables too", "/own/containerd.sock", "/own/docker.sock", "/own/podman.sock", "/vm/docker.sock")

	other := filepath.Join(home, "other")
	context(other, "d4", `{"Endpoints": {"docker": {"Host": "unix:///other/docker.sock"}}}`)
	t.Setenv("DOCKER_CONFIG", other)
	t.Setenv("DOCKER_HOST", "unix://"+home) // with it all sockets in there would be closed
	t.Setenv("CONTAINER_HOST", "unix://docker.sock")
	t.Setenv("CONTAINERD_ADDRESS", os.DevNull)
	expect("another directory of docker, and no sockets", "/other/docker.sock")
}
