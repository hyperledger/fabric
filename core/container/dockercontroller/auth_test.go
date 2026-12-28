/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package dockercontroller

import (
	"encoding/base64"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging/floggingtest"
	"github.com/moby/moby/api/types/registry"
	"github.com/stretchr/testify/require"
)

func TestLoadDockerAuthConfigs(t *testing.T) {
	t.Run("config.json", func(t *testing.T) {
		homeDir := t.TempDir()
		configDir := filepath.Join(homeDir, ".docker")
		require.NoError(t, os.MkdirAll(configDir, 0o700))
		auth := base64.StdEncoding.EncodeToString([]byte("alice:secret"))
		config := `{"auths":{"registry.example.com":{"auth":"` + auth + `"},"token.example.com":{"identitytoken":"token"}}}`
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(config), 0o600))

		authConfigs, err := loadDockerAuthConfigs(configDir, homeDir)
		require.NoError(t, err)
		require.Equal(t, map[string]registry.AuthConfig{
			"registry.example.com": {
				Username:      "alice",
				Password:      "secret",
				ServerAddress: "registry.example.com",
			},
			"token.example.com": {
				IdentityToken: "token",
				ServerAddress: "token.example.com",
			},
		}, authConfigs)
	})

	t.Run("legacy .dockercfg", func(t *testing.T) {
		homeDir := t.TempDir()
		auth := base64.StdEncoding.EncodeToString([]byte("bob:password"))
		config := `{"legacy.example.com":{"auth":"` + auth + `"}}`
		require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".dockercfg"), []byte(config), 0o600))

		authConfigs, err := loadDockerAuthConfigs(filepath.Join(homeDir, ".docker"), homeDir)
		require.NoError(t, err)
		require.Equal(t, map[string]registry.AuthConfig{
			"legacy.example.com": {
				Username:      "bob",
				Password:      "password",
				ServerAddress: "legacy.example.com",
			},
		}, authConfigs)
	})

	t.Run("config.json takes precedence", func(t *testing.T) {
		homeDir := t.TempDir()
		configDir := filepath.Join(homeDir, ".docker")
		require.NoError(t, os.MkdirAll(configDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"auths":{}}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".dockercfg"), []byte(`{"legacy.example.com":{"username":"bob"}}`), 0o600))

		authConfigs, err := loadDockerAuthConfigs(configDir, homeDir)
		require.NoError(t, err)
		require.Empty(t, authConfigs)
	})

	t.Run("missing config", func(t *testing.T) {
		homeDir := t.TempDir()

		authConfigs, err := loadDockerAuthConfigs(filepath.Join(homeDir, ".docker"), homeDir)
		require.NoError(t, err)
		require.Empty(t, authConfigs)
	})

	t.Run("malformed config", func(t *testing.T) {
		homeDir := t.TempDir()
		configDir := filepath.Join(homeDir, ".docker")
		require.NoError(t, os.MkdirAll(configDir, 0o700))
		configPath := filepath.Join(configDir, "config.json")
		require.NoError(t, os.WriteFile(configPath, []byte(`{"auths":`), 0o600))

		_, err := loadDockerAuthConfigs(configDir, homeDir)
		require.ErrorContains(t, err, "parse Docker config "+configPath)
	})

	t.Run("invalid encoded credentials", func(t *testing.T) {
		homeDir := t.TempDir()
		configDir := filepath.Join(homeDir, ".docker")
		require.NoError(t, os.MkdirAll(configDir, 0o700))
		configPath := filepath.Join(configDir, "config.json")
		config := `{"auths":{"wrong-type":{"auth":42},"broken":{"auth":"not-base64"},"missing-colon":{"auth":"YQ=="},"valid":{"identitytoken":"token"}}}`
		require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))

		authConfigs, err := loadDockerAuthConfigs(configDir, homeDir)
		require.NoError(t, err)
		require.Len(t, authConfigs, 1)
		require.Equal(t, "token", authConfigs["valid"].IdentityToken)
	})
}

func TestLoadDockerAuthConfigsUsesDockerConfigEnv(t *testing.T) {
	homeDir := t.TempDir()
	configDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv(dockerConfigEnv, configDir)
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".dockercfg"), []byte(`{"legacy":{"username":"legacy"}}`), 0o600))
	configs, err := LoadDockerAuthConfigs()
	require.NoError(t, err)
	require.Empty(t, configs)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"auths":{"registry.example.com":{"username":"alice","password":"secret"}}}`), 0o600))

	authConfigs, err := LoadDockerAuthConfigs()
	require.NoError(t, err)
	require.Equal(t, "alice", authConfigs["registry.example.com"].Username)
	require.Equal(t, "secret", authConfigs["registry.example.com"].Password)
}

func TestLoadDockerAuthConfigsDoesNotRequireHomeWithDockerConfigEnv(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv(dockerConfigEnv, configDir)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"credsStore":"desktop","credHelpers":{"registry":"helper"}}`), 0o600))

	authConfigs, err := LoadDockerAuthConfigs()
	require.NoError(t, err)
	require.Empty(t, authConfigs)
}

func TestLoadDockerAuthConfigsFallsBackToAccountHome(t *testing.T) {
	t.Setenv(dockerConfigEnv, "")
	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, ".docker"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".docker", "config.json"), []byte(`{"auths":{"private.example":{"username":"alice","password":"secret"}}}`), 0o600))
	authConfigs, err := loadDockerAuthConfigsForUser(
		func() (string, error) { return "", errors.New("home directory unavailable") },
		func() (*user.User, error) { return &user.User{HomeDir: home}, nil },
	)
	require.NoError(t, err)
	require.Equal(t, "alice", authConfigs["private.example"].Username)
}

func TestLoadDockerAuthConfigsCannotDetermineAccountHome(t *testing.T) {
	t.Setenv(dockerConfigEnv, "")
	previousLogger := dockerLogger
	logger, recorder := floggingtest.NewTestLogger(t)
	dockerLogger = logger
	t.Cleanup(func() { dockerLogger = previousLogger })

	for _, tc := range []struct {
		name    string
		account *user.User
		err     error
	}{
		{name: "account lookup fails", err: errors.New("account unavailable")},
		{name: "account home empty", account: &user.User{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			configs, err := loadDockerAuthConfigsForUser(
				func() (string, error) { return "", errors.New("home directory unavailable") },
				func() (*user.User, error) { return tc.account, tc.err },
			)
			require.NoError(t, err)
			require.Nil(t, configs)
			require.Len(t, recorder.MessagesContaining("Could not determine the home directory"), 1)
		})
	}
}

func TestLoadDockerAuthConfigsWarnsAboutCredentialHelpersOnce(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(dockerConfigEnv, configDir)
	previousLogger := dockerLogger
	logger, recorder := floggingtest.NewTestLogger(t)
	dockerLogger = logger
	credentialHelpersWarningOnce = sync.Once{}
	t.Cleanup(func() {
		dockerLogger = previousLogger
		credentialHelpersWarningOnce = sync.Once{}
	})

	config := `{"credsStore":"desktop","credHelpers":{"other.example":"helper"},"auths":{"private.example":{"username":"alice","password":"secret"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(config), 0o600))
	for i := 0; i < 3; i++ {
		configs, err := LoadDockerAuthConfigs()
		require.NoError(t, err)
		require.Equal(t, "alice", configs["private.example"].Username)
	}
	require.Len(t, recorder.MessagesContaining("Docker credential helpers are unsupported for chaincode builds; inline credentials are used where present"), 1)
}
