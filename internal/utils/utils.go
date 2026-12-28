/**
# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package utils

import (
	"context"
	"fmt"
	"hash"
	"hash/fnv"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/davecgh/go-spew/spew"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/NVIDIA/gpu-operator/internal/consts"
)

// PreserveConfigMapVolumeNames keeps existing Pod templates stable on upgrade.
// Resolve names together so a ConfigMap cannot take another volume's fallback.
func PreserveConfigMapVolumeNames(volumes []corev1.Volume, mounts ...[]corev1.VolumeMount) {
	renames := make(map[string]string)
	claims := make(map[string]int)
	for _, v := range volumes {
		name := v.Name
		switch v.Name {
		case consts.RepoConfigVolumeName, consts.CertConfigVolumeName, consts.KernelModuleConfigVolumeName, consts.OperandConfigVolumeName:
			if v.ConfigMap != nil && v.ConfigMap.Name != v.Name && len(validation.IsDNS1123Label(v.ConfigMap.Name)) == 0 {
				name = v.ConfigMap.Name
				renames[v.Name] = name
			}
		}
		claims[name]++
	}

	// A fallback can itself be another role's requested name. Drop conflicting
	// renames together until every remaining name is unique.
	for changed := true; changed; {
		changed = false
		for fallback, name := range renames {
			if claims[name] > 1 {
				delete(renames, fallback)
				claims[fallback]++
				changed = true
			}
		}
	}
	if len(renames) == 0 {
		return
	}

	for i, v := range volumes {
		if name, ok := renames[v.Name]; ok {
			volumes[i].Name = name
		}
	}
	for _, group := range mounts {
		for i, mount := range group {
			if name, ok := renames[mount.Name]; ok {
				group[i].Name = name
			}
		}
	}
}

// GetFilesWithSuffix returns all files under a given base directory that have a specific suffix
// The operation is performed recursively on subdirectories as well
func GetFilesWithSuffix(baseDir string, suffixes ...string) ([]string, error) {
	var files []string
	err := filepath.Walk(baseDir, func(path string, info os.FileInfo, err error) error {
		// Error during traversal
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		// Skip non suffix files
		base := info.Name()
		for _, s := range suffixes {
			if strings.HasSuffix(base, s) {
				files = append(files, path)
				break
			}
		}
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("error traversing directory tree: %w", err)
	}
	return files, nil
}

var spewPrinter = spew.ConfigState{
	Indent:         " ",
	SortKeys:       true,
	DisableMethods: true,
	SpewKeys:       true,
}

// GetObjectHash returns an FNV-32a hash of the full object (all fields).
func GetObjectHash(obj any) string {
	hasher := fnv.New32a()
	spewPrinter.Fprintf(hasher, "%#v", obj)
	return fmt.Sprint(hasher.Sum32())
}

// GetObjectHashIgnoreEmptyKeys returns an FNV-32a hash of only the non-zero
// fields of a struct. Adding a new zero-valued field will not change
// the digest. Embedded structs are flattened.
//
// obj must be a struct or a pointer to a struct; other kinds (map, slice,
// scalar) or a nil pointer will panic, since only struct fields can be enumerated.
func GetObjectHashIgnoreEmptyKeys(obj any) string {
	hasher := fnv.New32a()
	hashNonZeroFields(hasher, reflect.Indirect(reflect.ValueOf(obj)))
	return fmt.Sprint(hasher.Sum32())
}

// isEffectivelyZero returns true if a field is zero-valued or is an empty
// slice/map. reflect.IsZero treats nil slices as zero but non-nil empty
// slices ([]T{}) as non-zero; we treat both as zero so that the digest
// is not affected by the distinction.
func isEffectivelyZero(fv reflect.Value) bool {
	if fv.IsZero() {
		return true
	}
	k := fv.Kind()
	return (k == reflect.Slice || k == reflect.Map) && fv.Len() == 0
}

// hashNonZeroFields hashes non-zero struct fields in alphabetical order by
// field name, so the digest is independent of field declaration order.
// Embedded (anonymous) structs are flattened into the same sorted pool.
func hashNonZeroFields(h hash.Hash32, v reflect.Value) {
	fields := reflect.VisibleFields(v.Type())
	sort.Slice(fields, func(a, b int) bool {
		return fields[a].Name < fields[b].Name
	})
	for _, f := range fields {
		if f.Anonymous {
			continue
		}
		fv := v.FieldByIndex(f.Index)
		if !isEffectivelyZero(fv) {
			fmt.Fprintf(h, "%s:", f.Name)
			spewPrinter.Fprintf(h, "%#v", fv.Interface())
		}
	}
}

func GetStringHash(s string) string {
	hasher := fnv.New32a()
	if _, err := hasher.Write([]byte(s)); err != nil {
		panic(err)
	}
	return rand.SafeEncodeString(fmt.Sprint(hasher.Sum32()))
}

// PrependPathListEnvvar prepends a specified list of strings to a specified envvar and returns its value.
func PrependPathListEnvvar(envvar string, prepend ...string) string {
	if len(prepend) == 0 {
		return os.Getenv(envvar)
	}
	current := filepath.SplitList(os.Getenv(envvar))
	return strings.Join(append(prepend, current...), string(filepath.ListSeparator))
}

// SetEnvVar adds or updates an envvar in the list of specified envvars and returns it.
func SetEnvVar(envvars []string, key, value string) []string {
	envvars = slices.DeleteFunc(envvars, func(e string) bool {
		return strings.HasPrefix(e, key+"=")
	})
	return append(envvars, key+"="+value)
}

// WriteFileAtomically writes content to the specified file via a temp file + rename,
// so readers never observe a partially written file.
func WriteFileAtomically(path, content string) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	// Best-effort cleanup; on success the rename moves the temp file away first.
	defer func() { _ = os.Remove(tmpFile.Name()) }() //nolint:gosec

	if _, err := tmpFile.WriteString(content); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write temporary file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file: %w", err)
	}
	if err := os.Rename(tmpFile.Name(), path); err != nil {
		return fmt.Errorf("error moving temporary file to %q: %w", path, err)
	}
	return nil
}

// EnsureFinalizer adds a finalizer to an object that has not been marked for deletion.
// It is idempotent and returns an error only if an attempt to add the finalizer has failed.
func EnsureFinalizer(ctx context.Context, c client.Client, o client.Object, finalizer string) error {
	if !o.GetDeletionTimestamp().IsZero() || controllerutil.ContainsFinalizer(o, finalizer) {
		return nil
	}

	original := o.DeepCopyObject().(client.Object)
	controllerutil.AddFinalizer(o, finalizer)
	return c.Patch(ctx, o, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}
