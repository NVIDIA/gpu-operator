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

// Package diagnostics collects the diagnostics needed to troubleshoot an NVIDIA
// GPU Operator deployment into a directory.
package diagnostics

import (
	"context"
	"fmt"
	"io"
	"os"

	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/writer"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/NVIDIA/gpu-operator/internal/info"
)

const (
	logFileName       = "must-gather.log"
	stderrLogFileName = "must-gather.stderr.log"
)

// Options configures a must-gather run.
type Options struct {
	// ArtifactDir is the directory the artifacts are written to. It is created
	// if it does not exist.
	ArtifactDir string
	// WriteVersion additionally records the GPU Operator version in a "version"
	// file, as expected from an OpenShift must-gather plugin image.
	WriteVersion bool
}

// Run collects the GPU Operator diagnostics of the cluster the current
// kubeconfig (or in-cluster configuration) points at.
func Run(ctx context.Context, opts Options) error {
	artifactDir := opts.ArtifactDir
	// Writing to a directory of the caller's choosing is the purpose of the tool.
	if err := os.MkdirAll(artifactDir, 0o755); err != nil { //nolint:gosec
		return fmt.Errorf("failed to create artifact directory: %w", err)
	}

	logFile, err := createArtifact(artifactDir, logFileName)
	if err != nil {
		return fmt.Errorf("failed to create log file: %w", err)
	}
	defer logFile.Close()
	stderrLogFile, err := createArtifact(artifactDir, stderrLogFileName)
	if err != nil {
		return fmt.Errorf("failed to create stderr log file: %w", err)
	}
	defer stderrLogFile.Close()

	// Everything is logged to stdout and must-gather.log; failures are additionally
	// collected in must-gather.stderr.log so that they are easy to spot.
	logger := log.New()
	logger.SetOutput(io.MultiWriter(os.Stdout, logFile))
	logger.AddHook(&writer.Hook{
		Writer:    stderrLogFile,
		LogLevels: []log.Level{log.PanicLevel, log.FatalLevel, log.ErrorLevel, log.WarnLevel},
	})

	if opts.WriteVersion {
		version := fmt.Sprintf("NVIDIA GPU Operator\n%s\n", info.GetVersionString())
		if err := writeArtifact(artifactDir, "version", []byte(version)); err != nil {
			logger.Errorf("Failed to write version file: %v", err)
		}
	}
	logger.Infof("Using ARTIFACT_DIR=%s", artifactDir)

	g, err := newGatherer(logger, artifactDir, stderrLogFile)
	if err != nil {
		logger.Errorf("%v", err)
		return err
	}
	if err := g.gather(ctx); err != nil {
		logger.Errorf("%v", err)
		return err
	}

	logger.Infof("All done! Logs saved into %s.", artifactDir)
	return nil
}

func newGatherer(logger *log.Logger, artifactDir string, execOutput io.Writer) (*gatherer, error) {
	restConfig, err := ctrlconfig.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig: %w", err)
	}
	// The default client-side rate limit (5 QPS) makes gathering needlessly slow on
	// clusters with many operand pods.
	restConfig.QPS = 50
	restConfig.Burst = 100

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	dynamicClient, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create http client: %w", err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create REST mapper: %w", err)
	}

	return &gatherer{
		log:         logger,
		artifactDir: artifactDir,
		execOutput:  execOutput,
		kube:        kubeClient,
		dynamic:     dynamicClient,
		mapper:      mapper,
		getTable:    newTableGetter(kubeClient.CoreV1().RESTClient()),
		exec:        newPodExecer(restConfig, kubeClient),
	}, nil
}
