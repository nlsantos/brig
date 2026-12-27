/*
   trill: a lightweight wrapper for Podman/Docker REST API calls
   Copyright (C) 2025  Neil Santos

   This program is free software: you can redistribute it and/or modify
   it under the terms of the GNU General Public License as published by
   the Free Software Foundation, either version 3 of the License, or
   (at your option) any later version.

   This program is distributed in the hope that it will be useful,
   but WITHOUT ANY WARRANTY; without even the implied warranty of
   MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
   GNU General Public License for more details.
*/

// Package trill houses a thin wrapper for communicating with podman
// and Docker via their REST API.
package trill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/charlievieth/fastwalk"
	"github.com/docker/docker/pkg/jsonmessage"
	imagespec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/go-archive"
	"github.com/moby/go-archive/compression"
	mobyclient "github.com/moby/moby/client"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/nlsantos/brig/writ"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/term"
)

// BuildContainerImage builds the OCI image to be used by the
// devcontainer.
//
// Requires metadata parsed from a devccontainer.json configuration
// file and a tag to apply to the built OCI image.
//
// TODO: Add a flag to toggle deletion of the context tarball after
// the creation of the OCI image
func (c *Client) BuildContainerImage(contextPath string, dockerfilePath string, imageTag string, buildOpts *mobyclient.ImageBuildOptions, skipIfAvailable bool, suppressOutput bool) (err error) {
	imageTagAvailable := c.IsImageTagAvailable(imageTag)
	if skipIfAvailable && imageTagAvailable {
		slog.Info("image tag available locally; skipping building image as instructed", "image", imageTag)
		return nil
	}

	slog.Debug("building container image", "tag", imageTag)
	fmt.Printf("Building image and tagging it as %s...\n", imageTag)

	// While it's possible to have the REST API build an OCI image
	// without having an intermediary tarball, I like having it around
	// so it's easier to debug issues pertaining to the context
	// tarball.
	contextArchivePath, err := buildContextArchive(contextPath, dockerfilePath)
	if err != nil {
		return err
	}
	contextArchive, err := os.Open(contextArchivePath)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			return
		}

		// contextArchive is closed automatically by the ImageBuild
		// API call
		if err = os.Remove(contextArchive.Name()); err != nil {
			slog.Error("failed cleaning up context archive", "path", contextArchive.Name(), "error", err)
			return
		}
	}()

	if buildOpts == nil {
		buildOpts = &mobyclient.ImageBuildOptions{
			Context:    contextArchive,
			Dockerfile: dockerfilePath,
			Platforms: []ocispec.Platform{{
				Architecture: c.Platform.Architecture,
				OS:           c.Platform.OS,
			}},
			Remove:         true,
			SuppressOutput: suppressOutput,
			Tags:           []string{imageTag},
		}
	} else {
		buildOpts.Context = contextArchive
	}
	// TODO: Support more of the build options offered by the
	// devcontainer spec
	buildResp, err := c.mobyClient.ImageBuild(context.Background(), contextArchive, *buildOpts)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			return
		}

		if err = buildResp.Body.Close(); err != nil {
			slog.Error("could not close build response", "error", err)
		}
	}()

	if suppressOutput {
		fmt.Printf("Building image using %s...\n", buildOpts.Dockerfile)
	}

	decoder := json.NewDecoder(buildResp.Body)
	for {
		var msg struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}

		if err = decoder.Decode(&msg); err == io.EOF {
			err = nil
			break
		} else if err != nil {
			slog.Error("error decoding JSON", "context", err)
			return err
		}

		// Maybe add fluff to the output to make it prettier?
		if msg.Stream != "" && !suppressOutput {
			PrefixedPrintf := NewPrefixedPrintf("BUILD", imageTag)
			PrefixedPrintf("%s", strings.ReplaceAll(msg.Stream, "\n", "\r\n"))
		}
		if msg.Error != "" {
			PrefixedPrintf := NewPrefixedPrintfError("BUILD")
			PrefixedPrintf("%s\r\n", msg.Error)
		}
	}

	return err
}

// BuildDevcontainerImage builds an OCI image based on options in a
// devcontainer.json.
//
// This is a very thin wrapper over BuildContainerImage.
func (c *Client) BuildDevcontainerImage(p *writ.DevcontainerParser, imageTag string, skipIfAvailable bool, suppressOutput bool) error {
	return c.BuildContainerImage(*p.Config.Context, *p.Config.DockerFile, imageTag, nil, skipIfAvailable, suppressOutput)
}

// InspectImage is a very thin wrapper around the ImageInspect API
// call.
func (c *Client) InspectImage(imageTag string) (imageCfg *imagespec.DockerOCIImageConfig, err error) {
	inspectResp, err := c.mobyClient.ImageInspect(context.Background(), imageTag)
	if err != nil {
		return nil, err
	}
	return inspectResp.Config, nil
}

// IsImageTagAvailable returns whether or not the container runtime
// already has an image tagged imageTag.
func (c *Client) IsImageTagAvailable(imageTag string) bool {
	imageCfg, err := c.InspectImage(imageTag)
	return err == nil && imageCfg != nil
}

// PullContainerImage pulls the OCI image from a remtoe registry so it
// can be used in the creation of a devcontainer.
//
// TODO: Implement a privilege function to support authentication so
// images can be pulled from private repositories
func (c *Client) PullContainerImage(imageTag string, skipIfAvailable bool, suppressOutput bool) (err error) {
	imageTagAvailable := c.IsImageTagAvailable(imageTag)
	if skipIfAvailable && imageTagAvailable {
		slog.Info("image tag available locally; skipping pulling image as instructed", "image", imageTag)
		return nil
	}

	slog.Debug("pulling image tag from remote registry", "tag", imageTag)
	fmt.Printf("Pulling %s from remote registry...\n", imageTag)
	pullResp, err := c.mobyClient.ImagePull(context.Background(), imageTag, mobyclient.ImagePullOptions{
		Platforms: []ocispec.Platform{{
			Architecture: c.Platform.Architecture,
			OS:           c.Platform.OS,
		}},
	})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			return
		}

		if err := pullResp.Close(); err != nil {
			slog.Error("could not close pull response", "error", err)
		}
	}()

	if suppressOutput {
		if err := pullResp.Wait(context.Background()); err != nil {
			return err
		}
	} else {
		stdoutFd := os.Stdout.Fd()
		isTerm := term.IsTerminal(int(stdoutFd))
		streamWriter := NewPrefixedStreamWriter(os.Stdout, "PULL", imageTag)
		if err := jsonmessage.DisplayJSONMessagesStream(pullResp, streamWriter, stdoutFd, isTerm, nil); err != nil {
			slog.Error("error encountered while pulling image", "tag", imageTag, "error", err)
			return err
		}
	}

	return err
}

// buildContextExcludesList builds a list of files to be excluded in
// the creation of the context tarball.
//
// Requires ctxDir, the path of the context directory to search
// .containerignore/.dockerignore in.
//
// This integrates support for .containerignore/.dockerignore during
// the creation of the context tarball.
//
// TODO: Investigate how Podman and Docker handle ignore files deeper
// in the context's directory structure; it might be necessary to walk
// the directory and gather all of them.
func buildContextExcludesList(ctxDir string) []string {
	slog.Debug("checking for .containerignore/.dockerignore in context directory")
	ignoreFile := filepath.Join(ctxDir, ".containerignore")
	if _, err := os.Stat(ignoreFile); os.IsNotExist(err) {
		ignoreFile = filepath.Join(ctxDir, ".dockerignore")
	}

	var excludes []string
	f, err := os.Open(ignoreFile)
	if err != nil {
		if os.IsNotExist(err) {
			return excludes
		}
		slog.Error(fmt.Sprintf("error opening %s; %v", ignoreFile, err))
		panic(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			slog.Error("could not close ignore file handle", "error", err)
		}
	}()

	if excludes, err = ignorefile.ReadAll(f); err != nil {
		slog.Error(fmt.Sprintf("error parsing %s; %v", ignoreFile, err))
	}
	slog.Debug(fmt.Sprintf("applying %d exclusion patterns", len(excludes)))
	return excludes
}

// buildContextArchive gathers the context directory into a tarball.
//
// Creates a tarball rooted at ctxDir and returns the path to the
// created file if successful. If any errors are encountered, returns
// an empty string and the error.
//
// The created file is guaranteed to be unique in the system at the
// time of creation.
//
// While it's possible to build an OCI image without an intermediary
// file, having it makes it easier to debug issues related to the
// context tarball.
func buildContextArchive(rawCtxDir string, dockerfilePath string) (string, error) {
	// Check if ctxDir is a symlink; if it is, resolve first
	ctxDir, err := filepath.EvalSymlinks(rawCtxDir)
	if err != nil {
		slog.Error("unable to resolve context directory", "error", err)
		return "", err
	}

	ctxDir, err = filepath.Abs(ctxDir)
	if err != nil {
		slog.Error("unable to resolve context directory to absolute path", "error", err)
		return "", err
	}

	tempFile, err := os.CreateTemp("", fmt.Sprintf(".ctx-%s-*.tar.gz", filepath.Base(ctxDir)))
	slog.Debug(fmt.Sprintf("building a context archive for the container as %s", tempFile.Name()))
	if err != nil {
		return "", err
	}
	defer func() {
		if err := tempFile.Close(); err != nil {
			slog.Error("could not close tempfile", "error", err)
		}
	}()

	excludesList := buildContextExcludesList(ctxDir)
	ignoreMatcher, err := patternmatcher.New(excludesList)
	if err != nil {
		return "", err
	}

	ctxFilePaths := []string{dockerfilePath}
	fastwalkConf := fastwalk.Config{
		Follow:  true,
		ToSlash: true,
	}
	err = fastwalk.Walk(&fastwalkConf, ctxDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			slog.Error("error while walking for context tarball", "path", path, "error", err)
			return err
		}

		if match, err := ignoreMatcher.MatchesOrParentMatches(path); err != nil {
			if match {
				slog.Error("path ignored for context tarball", "path", path)
				return nil
			}
			slog.Error("error while trying to match against ignore list", "path", path, "error", err)
			return err
		}

		hardpath, err := filepath.EvalSymlinks(path)
		if err != nil {
			slog.Error("error while trying to resolve hardpath", "path", path, "error", err)
			return err
		}

		if !d.IsDir() {
			relPath, err := filepath.Rel(ctxDir, hardpath)
			if err != nil {
				return err
			}
			ctxFilePaths = append(ctxFilePaths, relPath)
		}

		return nil
	})
	if err != nil {
		return "", err
	}

	tarOpts := &archive.TarOptions{
		// Assign ownership of files to root so we don't run into
		// namespace mapping issues when using Podman.
		//
		// TODO: Switch this over to the value of remoteUser if
		// specified in the devcontainer config.
		ChownOpts: &archive.ChownOpts{
			UID: 0,
			GID: 0,
		},
		Compression:      compression.Gzip,
		ExcludePatterns:  excludesList,
		IncludeFiles:     ctxFilePaths,
		IncludeSourceDir: false,
		NoLchown:         true,
	}

	ctxReader, err := archive.TarWithOptions(ctxDir, tarOpts)
	if err != nil {
		return "", err
	}

	_, err = io.Copy(tempFile, ctxReader)
	if err == nil {
		return tempFile.Name(), err
	}
	return "", err
}
