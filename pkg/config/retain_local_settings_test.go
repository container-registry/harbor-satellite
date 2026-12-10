package config

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func startupAppConfig() AppConfig {
	return AppConfig{
		UseUnsecure:      true,
		BringOwnRegistry: true,
		LocalRegistryCredentials: RegistryCredentials{
			URL:      "http://byo.example.com:5000",
			Username: "byo-user",
			Password: "byo-password",
		},
		DirectDelivery: DirectDeliveryConfig{Enabled: true, ImageDir: "/var/lib/images"},
		SPIFFE:         SPIFFEConfig{Enabled: true, EndpointSocket: "unix:///run/spire.sock", ExpectedServerID: "spiffe://example.org/gc"},
	}
}

func TestRetainLocalSettings(t *testing.T) {
	t.Run("keeps the startup settings when the fetched config omits them", func(t *testing.T) {
		remote := &Config{AppConfig: AppConfig{HeartbeatInterval: "@every 00h00m30s"}}
		local := startupAppConfig()

		RetainLocalSettings(remote, &local)

		want := startupAppConfig()
		want.HeartbeatInterval = "@every 00h00m30s"
		require.Equal(t, want, remote.AppConfig)
	})

	t.Run("fetched values win", func(t *testing.T) {
		fetched := AppConfig{
			UseUnsecure:      true,
			BringOwnRegistry: true,
			LocalRegistryCredentials: RegistryCredentials{
				URL:      "http://other.example.com:5000",
				Username: "other-user",
				Password: "other-password",
			},
			DirectDelivery: DirectDeliveryConfig{Enabled: true, ImageDir: "/other"},
			SPIFFE:         SPIFFEConfig{Enabled: true, EndpointSocket: "unix:///other.sock", ExpectedServerID: "spiffe://other.org/gc"},
		}
		remote := &Config{AppConfig: fetched}
		local := startupAppConfig()
		local.UseUnsecure = false

		RetainLocalSettings(remote, &local)

		require.Equal(t, fetched, remote.AppConfig)
	})

	t.Run("fills the fields a partial block omits", func(t *testing.T) {
		local := startupAppConfig()
		remote := &Config{AppConfig: AppConfig{
			LocalRegistryCredentials: RegistryCredentials{URL: local.LocalRegistryCredentials.URL},
			DirectDelivery:           DirectDeliveryConfig{Enabled: true},
			SPIFFE:                   SPIFFEConfig{Enabled: true},
		}}

		RetainLocalSettings(remote, &local)

		require.Equal(t, startupAppConfig(), remote.AppConfig)
	})

	t.Run("does not send local credentials to another registry", func(t *testing.T) {
		local := startupAppConfig()
		other := RegistryCredentials{URL: "http://other.example.com:5000"}
		remote := &Config{AppConfig: AppConfig{LocalRegistryCredentials: other}}

		RetainLocalSettings(remote, &local)

		require.Equal(t, other, remote.AppConfig.LocalRegistryCredentials)
	})

	t.Run("does not turn on settings that were never set", func(t *testing.T) {
		remote := &Config{AppConfig: AppConfig{HeartbeatInterval: "@every 00h00m30s"}}
		local := AppConfig{}

		RetainLocalSettings(remote, &local)

		require.Equal(t, AppConfig{HeartbeatInterval: "@every 00h00m30s"}, remote.AppConfig)
	})

	t.Run("nil arguments are ignored", func(t *testing.T) {
		local := startupAppConfig()
		require.NotPanics(t, func() {
			RetainLocalSettings(nil, &local)
			RetainLocalSettings(&Config{}, nil)
		})
	})
}

// A satellite started with --byo-registry or --direct-delivery must keep them
// after it writes a Ground Control config that does not mention them and
// reloads it from disk.
func TestRetainLocalSettingsSurvivesWriteAndReload(t *testing.T) {
	// ReloadConfig lets this variable override the stored use_unsecure.
	t.Setenv("USE_UNSECURE", "")

	dir := t.TempDir()
	local := startupAppConfig()
	cm, err := NewConfigManager(
		filepath.Join(dir, "config.json"),
		filepath.Join(dir, "prev.json"),
		"token",
		"http://gc:8080",
		false,
		&Config{AppConfig: local},
	)
	require.NoError(t, err)

	var remote Config
	require.NoError(t, json.Unmarshal([]byte(`{"app_config":{"heartbeat_interval":"@every 00h00m30s"}}`), &remote))
	RetainLocalSettings(&remote, &local)

	validated, _, err := ValidateAndEnforceDefaults(&remote, cm.DefaultGroundControlURL)
	require.NoError(t, err)
	require.NoError(t, cm.WriteConfigToDisk(validated))
	_, _, err = cm.ReloadConfig()
	require.NoError(t, err)

	require.True(t, cm.GetOwnRegistry())
	require.Equal(t, "http://byo.example.com:5000", cm.GetLocalRegistryURL())
	require.Equal(t, local.DirectDelivery, cm.GetDirectDeliveryConfig())
	require.Equal(t, local.SPIFFE, cm.GetSPIFFEConfig())
	require.True(t, cm.UseUnsecure())
	require.Equal(t, "@every 00h00m30s", cm.GetHeartbeatInterval())
}
