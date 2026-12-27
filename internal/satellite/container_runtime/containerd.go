package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	containerdCertsDir   = "/etc/containerd/certs.d"
	containerdConfigPath = "/etc/containerd/config.toml"
)

// Names of the containerd plugin that holds the CRI registry settings.
const (
	criPluginV1       = "cri"                         // config version 1
	criPluginV2       = "io.containerd.grpc.v1.cri"   // config version 2
	criImagesPluginV3 = "io.containerd.cri.v1.images" // config version 3, containerd 2.x only
)

// setContainerdConfig writes hosts.toml for multiple upstream registries and updates containerd registry plugin
func setContainerdConfig(upstreamRegistries []string, proxyEndpoint string) (string, error) {
	backupPath, err := configureContainerd(containerdConfigPath)
	if err != nil {
		return backupPath, fmt.Errorf("failed to configure registry plugin: %w", err)
	}

	for _, registryURL := range upstreamRegistries {
		if err := writeContainerdHostToml(registryURL, proxyEndpoint); err != nil {
			return backupPath, fmt.Errorf("failed to configure containerd for %s: %w", registryURL, err)
		}
	}

	return backupPath, nil
}

// writeContainerdHostToml creates or updates hosts.toml for a registry
func writeContainerdHostToml(registryURL, proxyEndpoint string) error {
	dir := filepath.Join(containerdCertsDir, registryURL)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	if !strings.HasPrefix(registryURL, "http://") && !strings.HasPrefix(registryURL, "https://") {
		registryURL = "https://" + registryURL
	}

	path := filepath.Join(dir, "hosts.toml")

	// backup existing hosts.toml before overwrite
	bkPath, err := backupFile(path)
	if err != nil {
		return fmt.Errorf("failed to backup %s: %w", path, err)
	}

	var cfg ContainerdHosts

	if _, err := os.Stat(path); err == nil {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return fmt.Errorf("failed to parse %s: %w", path, err)
		}
	}

	if cfg.Host == nil {
		cfg.Host = make(map[string]Host)
	}
	cfg.Server = registryURL

	if !strings.HasPrefix(proxyEndpoint, "http://") && !strings.HasPrefix(proxyEndpoint, "https://") {
		proxyEndpoint = "http://" + proxyEndpoint
	}

	cfg.Host[proxyEndpoint] = Host{
		Capabilities: []string{"pull", "resolve"},
	}

	f, err := os.Create(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("failed to open %s for writing: %w", path, err)
	}
	defer func() {
		_ = f.Close()
	}()

	if err := toml.NewEncoder(f).Encode(cfg); err != nil {
		if bkPath != "" {
			if restoreErr := restoreBackup(bkPath, path); restoreErr != nil {
				return fmt.Errorf("failed to encode hosts.toml and rollback failed: %w", restoreErr)
			}
		}
		return fmt.Errorf("failed to encode hosts.toml, rolled back: %w", err)
	}

	return nil
}

// configureContainerd updates only the registry config path in containerd main config
func configureContainerd(configPath string) (string, error) {
	bkPath, err := backupFile(configPath)
	if err != nil {
		return "", fmt.Errorf("failed to backup containerd config: %w", err)
	}

	cfg, err := loadToml(configPath)
	if err != nil {
		return bkPath, err
	}

	// do not overwrite existing config
	if err := setRegistryConfigPath(cfg); err != nil {
		return bkPath, fmt.Errorf("%s left unchanged: %w", configPath, err)
	}

	f, err := os.Create(filepath.Clean(configPath))
	if err != nil {
		return bkPath, fmt.Errorf("failed to open %s for writing: %w", configPath, err)
	}
	defer func() {
		_ = f.Close()
	}()

	if err := toml.NewEncoder(f).Encode(cfg); err != nil {
		if bkPath != "" {
			if restoreErr := restoreBackup(bkPath, configPath); restoreErr != nil {
				return bkPath, fmt.Errorf("failed to write containerd config and rollback failed: %w", restoreErr)
			}
		}
		return bkPath, fmt.Errorf("failed to write containerd config, rolled back: %w", err)
	}

	return bkPath, nil
}

// setRegistryConfigPath points the CRI registry settings in cfg at the certs.d
// directory that holds the hosts.toml files.
func setRegistryConfigPath(cfg map[string]any) error {
	if len(cfg) == 0 {
		// Version 2 is the only format that both containerd 1.x and 2.x read.
		cfg["version"] = int64(2)
	}

	plugins := loadNestedMap(cfg, "plugins")
	for _, name := range registryPlugins(cfg["version"]) {
		registry := loadNestedMap(loadNestedMap(plugins, name), "registry")
		if key := conflictingRegistryKey(registry); key != "" {
			return fmt.Errorf("containerd does not accept config_path together with the existing registry.%s in plugin %q", key, name)
		}
		registry["config_path"] = containerdCertsDir
	}

	return nil
}

// registryPlugins returns the plugins that hold the CRI registry settings in a
// containerd config file of the given version. containerd only logs or ignores
// a plugin name it does not know, so a wrong name leaves the mirrors unused.
func registryPlugins(version any) []string {
	switch version {
	case int64(2):
		// containerd 2.x migrates this plugin to its own name on startup.
		return []string{criPluginV2}
	case nil, int64(1):
		// containerd 1.x reads the short name here and 2.x reads only its own.
		return []string{criPluginV1, criImagesPluginV3}
	default:
		return []string{criImagesPluginV3}
	}
}

// conflictingRegistryKey returns the older registry setting that containerd
// rejects next to config_path, or "" if there is none. With both set, the whole
// CRI plugin fails to load and the node cannot run pods.
func conflictingRegistryKey(registry map[string]any) string {
	if mirrors, ok := registry["mirrors"].(map[string]any); ok && len(mirrors) > 0 {
		return "mirrors"
	}

	if configs, ok := registry["configs"].(map[string]any); ok {
		for _, host := range configs {
			if settings, ok := host.(map[string]any); ok && settings["tls"] != nil {
				return "configs.tls"
			}
		}
	}

	return ""
}

// loadToml loads existing TOML into a flexible type
func loadToml(path string) (map[string]any, error) {
	cfg := make(map[string]any)
	if _, err := os.Stat(path); err == nil {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", path, err)
		}
	}
	return cfg, nil
}

func loadNestedMap(parent map[string]any, key string) map[string]any {
	if v, ok := parent[key]; ok {
		if m, ok := v.(map[string]any); ok {
			return m
		}
	}
	newMap := make(map[string]any)
	parent[key] = newMap
	return newMap
}
