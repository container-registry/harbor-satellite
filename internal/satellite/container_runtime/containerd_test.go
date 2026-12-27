package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// configPathOf returns the registry config_path of a plugin in a config file.
func configPathOf(t *testing.T, path, plugin string) any {
	t.Helper()

	cfg, err := loadToml(path)
	require.NoError(t, err)

	return loadNestedMap(loadNestedMap(loadNestedMap(cfg, "plugins"), plugin), "registry")["config_path"]
}

func TestConfigureContainerdWritesPluginOfConfigVersion(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		want     []string
	}{
		{
			// What "containerd config default" of containerd 1.7 writes, and the
			// usual starting point of a kubeadm node.
			name: "version 2",
			existing: `version = 2
[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = "registry.k8s.io/pause:3.9"
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = ""
    [plugins."io.containerd.grpc.v1.cri".registry.configs]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors]
`,
			want: []string{criPluginV2},
		},
		{
			name:     "version 3",
			existing: "version = 3\n",
			want:     []string{criImagesPluginV3},
		},
		{
			name:     "version 1",
			existing: "version = 1\n",
			want:     []string{criPluginV1, criImagesPluginV3},
		},
		{
			name:     "no version",
			existing: "root = \"/var/lib/containerd\"\n",
			want:     []string{criPluginV1, criImagesPluginV3},
		},
		{
			name: "no config file",
			want: []string{criPluginV2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if tt.existing != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.existing), 0o600))
			}

			_, err := configureContainerd(path)
			require.NoError(t, err)

			for _, plugin := range []string{criPluginV1, criPluginV2, criImagesPluginV3} {
				var want any
				for _, name := range tt.want {
					if name == plugin {
						want = containerdCertsDir
					}
				}
				require.Equal(t, want, configPathOf(t, path, plugin), plugin)
			}
		})
	}
}

func TestConfigureContainerdNewFileIsVersion2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	_, err := configureContainerd(path)
	require.NoError(t, err)

	cfg, err := loadToml(path)
	require.NoError(t, err)
	require.Equal(t, int64(2), cfg["version"])
}

func TestConfigureContainerdKeepsOtherSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`version = 2
root = "/data/containerd"
[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = "registry.k8s.io/pause:3.9"
`), 0o600))

	_, err := configureContainerd(path)
	require.NoError(t, err)

	cfg, err := loadToml(path)
	require.NoError(t, err)
	require.Equal(t, "/data/containerd", cfg["root"])
	require.Equal(t, "registry.k8s.io/pause:3.9", loadNestedMap(loadNestedMap(cfg, "plugins"), criPluginV2)["sandbox_image"])
}

func TestConfigureContainerdLeavesConflictingConfigUnchanged(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		wantErr  string
	}{
		{
			name: "mirrors",
			existing: `version = 2
[plugins."io.containerd.grpc.v1.cri".registry.mirrors."docker.io"]
  endpoint = ["https://mirror.example.com"]
`,
			wantErr: "registry.mirrors",
		},
		{
			name: "configs with tls",
			existing: `version = 2
[plugins."io.containerd.grpc.v1.cri".registry.configs."registry.example.com".tls]
  ca_file = "/etc/ssl/registry.crt"
`,
			wantErr: "registry.configs.tls",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tt.existing), 0o600))

			_, err := configureContainerd(path)
			require.ErrorContains(t, err, tt.wantErr)

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tt.existing, string(got))
		})
	}
}
