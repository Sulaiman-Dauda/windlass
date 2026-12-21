package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// A scratch container is a throwaway copy of a project's database container
// that a backup loads its dump into to prove the dump restores. It runs the
// same image with the same environment, so the image's entrypoint makes the
// same users and database, but it has no network and no mounts, so it can
// reach nothing of the project's and nothing reaches it.

const (
	labelScratch        = "windlass.helper"
	labelScratchValue   = "verify"
	labelScratchStarted = "windlass.verify.started"
)

// errNotScratch is RemoveScratch's refusal of a container it did not make.
var errNotScratch = errors.New("not a Windlass verify container")

func (d dockerLocal) StartScratch(ctx context.Context, from string, memoryBytes int64) (string, error) {
	cli, err := d.l.docker()
	if err != nil {
		return "", err
	}
	d.removeOldScratch(ctx, cli)
	src, err := cli.ContainerInspect(ctx, from, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect the database container: %w", err)
	}
	c := src.Container
	if c.Config == nil || c.Image == "" {
		return "", errors.New("the database container has no image")
	}
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: "windlass-verify-" + hex.EncodeToString(nonce),
		Config: &container.Config{
			// The image ID, not its tag: the copy runs exactly what made the dump.
			Image:       c.Image,
			Env:         c.Config.Env,
			Entrypoint:  c.Config.Entrypoint,
			Cmd:         c.Config.Cmd,
			User:        c.Config.User,
			WorkingDir:  c.Config.WorkingDir,
			Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
			Labels: map[string]string{
				labelScratch:        labelScratchValue,
				labelScratchStarted: strconv.FormatInt(time.Now().Unix(), 10),
			},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			Resources:   container.Resources{Memory: memoryBytes, MemorySwap: memoryBytes},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create the throwaway database: %w", err)
	}
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		_ = removeScratch(ctx, cli, created.ID)
		return "", fmt.Errorf("start the throwaway database: %w", err)
	}
	return created.ID, nil
}

func (d dockerLocal) RemoveScratch(ctx context.Context, id string) error {
	cli, err := d.l.docker()
	if err != nil {
		return err
	}
	res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if res.Container.Config == nil || res.Container.Config.Labels[labelScratch] != labelScratchValue {
		return errNotScratch
	}
	return removeScratch(ctx, cli, id)
}

// removeScratch removes a scratch container and its anonymous volumes, even
// when ctx has ended.
func removeScratch(ctx context.Context, cli *client.Client, id string) error {
	rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_, err := cli.ContainerRemove(rm, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	return err
}

// removeOldScratch removes scratch containers a crash left running. Ones
// younger than leftoverAge may belong to another project's backup.
func (d dockerLocal) removeOldScratch(ctx context.Context, cli *client.Client) {
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", labelScratch+"="+labelScratchValue),
	})
	if err != nil {
		return
	}
	for _, c := range list.Items {
		started, err := strconv.ParseInt(c.Labels[labelScratchStarted], 10, 64)
		if err == nil && time.Since(time.Unix(started, 0)) < leftoverAge {
			continue
		}
		_ = removeScratch(ctx, cli, c.ID)
	}
}

func (d dockerLocal) RemoveHelpers(ctx context.Context, before time.Time) ([]string, error) {
	cli, err := d.l.docker()
	if err != nil {
		return nil, err
	}
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", labelScratch),
	})
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, c := range list.Items {
		if c.Labels[labelScratch] == "" || !time.Unix(c.Created, 0).Before(before) {
			continue
		}
		name := c.ID
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		// Only a scratch has anonymous volumes of its own. The volumes a
		// helper mounts are a project's.
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{
			Force: true, RemoveVolumes: c.Labels[labelScratch] == labelScratchValue,
		}); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
			continue
		}
		removed = append(removed, name)
	}
	return removed, errors.Join(errs...)
}
