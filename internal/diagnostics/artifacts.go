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

package diagnostics

import (
	"os"
	"path/filepath"
)

func (g *gatherer) createFile(fileName string) (*os.File, error) {
	return createArtifact(g.artifactDir, fileName)
}

func (g *gatherer) writeFile(fileName string, data []byte) error {
	return writeArtifact(g.artifactDir, fileName, data)
}

// writeArtifact creates the file the same way streamed artifacts are created, so
// that all artifacts end up with the same permissions.
func writeArtifact(artifactDir, fileName string, data []byte) error {
	f, err := createArtifact(artifactDir, fileName)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func createArtifact(artifactDir, fileName string) (*os.File, error) {
	return os.Create(filepath.Join(artifactDir, fileName)) //nolint:gosec
}
