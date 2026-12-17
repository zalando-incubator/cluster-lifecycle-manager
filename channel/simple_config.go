package channel

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	configRoot           = "cluster"
	poolConfigDir        = "node-pools"
	etcdConfigDir        = "etcd"
	cfManifestsConfigDir = "cf-manifests"
	defaultsFile         = "config-defaults.yaml"
	manifestsDir         = "manifests"
	deletionsFile        = "deletions.yaml"
	cfDeletionsFile      = "cf-deletions.yaml"
)

type SimpleConfig struct {
	pathPrefix  string
	baseDir     string
	allowDelete bool
}

func NewSimpleConfig(sourceName string, baseDir string, allowDelete bool) (*SimpleConfig, error) {
	abspath, err := filepath.Abs(path.Clean(baseDir))
	if err != nil {
		return nil, err
	}
	return &SimpleConfig{
		pathPrefix:  sourceName + "/",
		baseDir:     abspath,
		allowDelete: allowDelete,
	}, nil
}

func (c *SimpleConfig) readManifest(manifestDirectory string, name string) (Manifest, error) {
	filePath := path.Join(c.baseDir, manifestDirectory, name)
	res, err := os.ReadFile(filePath)
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{
		Path:     path.Join(c.pathPrefix, manifestDirectory, name),
		Contents: res,
	}, nil
}

func (c *SimpleConfig) StackManifest(manifestName string) (Manifest, error) {
	return c.readManifest(configRoot, manifestName)
}

func (c *SimpleConfig) CFManifests() ([]Manifest, error) {
	var result []Manifest

	cfManifestsDir := path.Join(c.baseDir, configRoot, cfManifestsConfigDir)
	files, err := os.ReadDir(cfManifestsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	for _, file := range files {
		if file.IsDir() {
			continue
		}
		if !strings.HasSuffix(file.Name(), ".yaml") && !strings.HasSuffix(file.Name(), ".yml") {
			continue
		}

		if file.Name() == cfDeletionsFile {
			continue
		}

		manifest, err := c.readManifest(path.Join(configRoot, cfManifestsConfigDir), file.Name())
		if err != nil {
			return nil, err
		}

		result = append(result, manifest)
	}

	return result, nil
}

func (c *SimpleConfig) EtcdManifest(manifestName string) (Manifest, error) {
	return c.readManifest(path.Join(configRoot, etcdConfigDir), manifestName)
}

func (c *SimpleConfig) NodePoolManifest(profileName string, manifestName string) (Manifest, error) {
	return c.readManifest(path.Join(configRoot, poolConfigDir, profileName), manifestName)
}

func (c *SimpleConfig) DefaultsManifests() ([]Manifest, error) {
	res, err := c.readManifest(configRoot, defaultsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return []Manifest{res}, nil
}

func (c *SimpleConfig) DeletionsManifests() ([]Manifest, error) {
	res, err := c.readManifest(path.Join(configRoot, manifestsDir), deletionsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return []Manifest{res}, nil
}

func (c *SimpleConfig) CFDeletionsManifests() ([]Manifest, error) {
	res, err := c.readManifest(path.Join(configRoot, cfManifestsConfigDir), cfDeletionsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return []Manifest{res}, nil
}

func (c *SimpleConfig) Components() ([]Component, error) {
	var result []Component

	componentsDir := path.Join(c.baseDir, configRoot, manifestsDir)
	components, err := os.ReadDir(componentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	for _, component := range components {
		if !component.IsDir() {
			continue
		}

		var manifests []Manifest

		componentDir := path.Join(componentsDir, component.Name())
		files, err := os.ReadDir(componentDir)
		if err != nil {
			return nil, err
		}

		for _, file := range files {
			if !strings.HasSuffix(file.Name(), ".yaml") && !strings.HasSuffix(file.Name(), ".yml") {
				continue
			}
			manifest, err := c.readManifest(path.Join(configRoot, manifestsDir, component.Name()), file.Name())
			if err != nil {
				return nil, err
			}

			manifests = append(manifests, manifest)
		}
		result = append(result, Component{
			Name:      component.Name(),
			Manifests: manifests,
		})
	}
	return result, nil
}

// TofuModule returns the provider-specific module tree, without following symlinks.
func (c *SimpleConfig) TofuModule() ([]ModuleFile, error) {
	root := filepath.Join(c.baseDir, configRoot, "nebius", "tofu")
	var files []ModuleFile
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) && name == root {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in OpenTofu module: %s", name)
		}
		if entry.IsDir() {
			if entry.Name() == ".terraform" {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("non-regular file in OpenTofu module: %s", name)
		}
		if !strings.HasSuffix(name, ".tf") && !strings.HasSuffix(name, ".tf.json") && entry.Name() != ".terraform.lock.hcl" {
			return nil
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		contents, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		files = append(files, ModuleFile{Path: filepath.ToSlash(rel), Contents: contents})
		return nil
	})
	return files, err
}

func (c *SimpleConfig) Delete() error {
	if !c.allowDelete {
		return nil
	}
	return os.RemoveAll(c.baseDir)
}
