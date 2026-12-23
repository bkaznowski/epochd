//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// container is what faketimectl needs to know about a Docker container.
type container struct {
	ID    string
	Name  string
	State struct{ Pid int }
}

// errNoContainer is returned when Docker knows no container by the given name.
var errNoContainer = errors.New("no such container")

// dockerAPI talks to the Docker daemon over its unix socket, so the docker command
// need not be installed.
type dockerAPI struct{ http *http.Client }

func newDockerAPI() (*dockerAPI, error) {
	socket := "/var/run/docker.sock"
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		path, ok := strings.CutPrefix(host, "unix://")
		if !ok {
			return nil, fmt.Errorf("DOCKER_HOST is %s: only a Docker daemon on this machine, on a unix:// socket, can be used", host)
		}
		socket = path
	}
	return &dockerAPI{http: &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}},
	}}, nil
}

func (d *dockerAPI) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach Docker: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(resp.Body).Decode(out)
	case http.StatusNotFound:
		return errNoContainer
	}
	return fmt.Errorf("docker answered %s", resp.Status)
}

func (d *dockerAPI) inspect(ctx context.Context, nameOrID string) (container, error) {
	var c container
	err := d.get(ctx, "/containers/"+url.PathEscape(nameOrID)+"/json", &c)
	c.Name = strings.TrimPrefix(c.Name, "/")
	return c, err
}

// find returns the running containers called name: the one with that name or ID, or
// else those of the Compose service with that name.
func (d *dockerAPI) find(ctx context.Context, name string) ([]container, error) {
	c, err := d.inspect(ctx, name)
	if err == nil {
		if c.State.Pid == 0 {
			return nil, fmt.Errorf("container %s is not running", name)
		}
		return []container{c}, nil
	}
	if !errors.Is(err, errNoContainer) {
		return nil, err
	}

	filter, err := json.Marshal(map[string][]string{"label": {"com.docker.compose.service=" + name}})
	if err != nil {
		return nil, err
	}
	var listed []struct {
		ID     string `json:"Id"`
		Labels map[string]string
	}
	if err := d.get(ctx, "/containers/json?filters="+url.QueryEscape(string(filter)), &listed); err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return nil, fmt.Errorf("no running container or Compose service is called %q", name)
	}
	var found []container
	for _, l := range listed {
		if p, q := l.Labels["com.docker.compose.project"], listed[0].Labels["com.docker.compose.project"]; p != q {
			return nil, fmt.Errorf("the Compose projects %s and %s both have a service %q; use a container name", q, p, name)
		}
		c, err := d.inspect(ctx, l.ID)
		if err != nil {
			return nil, err
		}
		found = append(found, c)
	}
	return found, nil
}
