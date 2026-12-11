/*
Copyright (c), NVIDIA CORPORATION.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/NVIDIA/gpu-operator/internal/diagnostics"
	"github.com/NVIDIA/gpu-operator/internal/info"
)

const (
	// pluginBinaryPath is where the binary is installed in the gpu-operator image.
	// `oc adm must-gather --image=<gpu-operator image>` invokes this exact path and
	// only copies back what is written to pluginArtifactDir.
	pluginBinaryPath  = "/usr/bin/gather"
	pluginArtifactDir = "/must-gather"
)

func main() {
	// The standard flag package is used instead of urfave/cli on purpose: cli
	// renders its help with text/template, which prevents the linker from pruning
	// unused methods and makes this binary ~20MB larger.
	artifactDir := flag.String("artifact-dir", os.Getenv("ARTIFACT_DIR"),
		"Directory to write the collected artifacts to; defaults to $ARTIFACT_DIR, or /tmp/nvidia-gpu-operator_<timestamp> if unset")
	showVersion := flag.Bool("version", false, "Print the version and exit")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"Collect NVIDIA GPU Operator diagnostics from a Kubernetes or OpenShift cluster\n\nUsage: %s [options]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println(info.GetVersionString())
		return
	}

	runsAsPlugin := os.Args[0] == pluginBinaryPath
	switch {
	case runsAsPlugin:
		*artifactDir = pluginArtifactDir
	case *artifactDir == "":
		*artifactDir = filepath.Join(os.TempDir(), "nvidia-gpu-operator_"+time.Now().Format("20060102_1504"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := diagnostics.Options{ArtifactDir: *artifactDir, WriteVersion: runsAsPlugin}
	if err := diagnostics.Run(ctx, opts); err != nil {
		log.Errorf("%v", err)
		stop()
		log.Exit(1)
	}
}
