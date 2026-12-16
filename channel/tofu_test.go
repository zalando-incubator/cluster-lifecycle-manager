package channel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTofuModuleTree(t *testing.T) {
	dir := t.TempDir()
	SetupConfig(t, dir, map[string]string{
		"cluster/nebius/tofu/main.tf":                         "root",
		"cluster/nebius/tofu/modules/cluster/main.tf":         "child",
		"cluster/nebius/tofu/.terraform.lock.hcl":             "lock",
		"cluster/nebius/tofu/terraform.tfstate":               "must not copy state",
		"cluster/nebius/tofu/.terraform/providers/ignored.tf": "ignored",
	})
	config, err := NewSimpleConfig("main", dir, false)
	require.NoError(t, err)
	files, err := config.TofuModule()
	require.NoError(t, err)
	require.Equal(t, []ModuleFile{
		{Path: ".terraform.lock.hcl", Contents: []byte("lock")},
		{Path: "main.tf", Contents: []byte("root")},
		{Path: "modules/cluster/main.tf", Contents: []byte("child")},
	}, files)
	require.NoError(t, os.Symlink("main.tf", filepath.Join(dir, "cluster/nebius/tofu/link.tf")))
	_, err = config.TofuModule()
	require.ErrorContains(t, err, "symlink")
}

func TestTofuModuleMissing(t *testing.T) {
	config, err := NewSimpleConfig("main", t.TempDir(), false)
	require.NoError(t, err)
	files, err := config.TofuModule()
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestCombinedTofuModuleUsesMainSource(t *testing.T) {
	mainDir, secondaryDir := t.TempDir(), t.TempDir()
	SetupConfig(t, mainDir, map[string]string{"cluster/nebius/tofu/main.tf": "main"})
	SetupConfig(t, secondaryDir, map[string]string{"cluster/nebius/tofu/main.tf": "secondary"})
	mainConfig, err := NewSimpleConfig("main", mainDir, false)
	require.NoError(t, err)
	secondaryConfig, err := NewSimpleConfig("secondary", secondaryDir, false)
	require.NoError(t, err)
	combined := &combinedConfig{configs: []Config{mainConfig, secondaryConfig}}
	files, err := combined.TofuModule()
	require.NoError(t, err)
	require.Equal(t, []ModuleFile{{Path: "main.tf", Contents: []byte("main")}}, files)
}
