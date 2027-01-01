package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ContainerSockets are the sockets of container daemons that the user has at a place of their
// own: those that the variables of docker, podman, buildkit and containerd name, and those of
// the contexts of docker. home is the home directory of the user.
func ContainerSockets(home string) (sockets []string) {
	add := func(endpoint string) {
		path, named := strings.CutPrefix(endpoint, "unix://")
		if !named && !filepath.IsAbs(endpoint) {
			return // over TCP or SSH
		}
		// What is there and is no socket stays as it is: a directory may hold others too.
		if info, err := os.Stat(path); filepath.IsAbs(path) && (err != nil || info.Mode().Type() == os.ModeSocket) {
			sockets = append(sockets, path)
		}
	}
	for _, name := range []string{"DOCKER_HOST", "CONTAINER_HOST", "BUILDKIT_HOST", "CONTAINERD_ADDRESS"} {
		add(strings.TrimSpace(os.Getenv(name)))
	}
	docker := os.Getenv("DOCKER_CONFIG")
	if docker == "" {
		docker = filepath.Join(home, ".docker")
	}
	contexts := filepath.Join(docker, "contexts", "meta")
	entries, _ := os.ReadDir(contexts) // most people have none
	for _, e := range entries {
		raw, err := ReadRegularFileMax(filepath.Join(contexts, e.Name(), "meta.json"), maxConfigFileBytes)
		var meta struct {
			Endpoints map[string]struct{ Host string }
		}
		if err != nil || json.Unmarshal(raw, &meta) != nil {
			continue // docker cannot use it either
		}
		for _, endpoint := range meta.Endpoints {
			add(endpoint.Host)
		}
	}
	return sockets
}
