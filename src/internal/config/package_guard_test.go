package config

import (
	"errors"
	"testing"

	"github.com/godbus/dbus/v5"
	ConfigManager "github.com/linuxdeepin/go-dbus-factory/org.desktopspec.ConfigManager"
	"github.com/stretchr/testify/require"
)

func TestPackageGuardEnabled(t *testing.T) {
	config := &Config{}
	enabled, err := config.PackageGuardEnabled()
	require.ErrorContains(t, err, "manager unavailable")
	require.False(t, enabled)

	manager := &ConfigManager.MockManager{}
	config.dsLastoreManager = manager
	query := func(value dbus.Variant, err error) {
		manager.MockInterfaceManager.On("Value", dbus.Flags(0), dSettingsKeyPackageGuardEnabled).
			Return(value, err).Once()
	}
	for _, want := range []bool{true, false} {
		query(dbus.MakeVariant(want), nil)
		enabled, err := config.PackageGuardEnabled()
		require.NoError(t, err)
		require.Equal(t, want, enabled)
	}
	query(dbus.MakeVariant("true"), nil)
	enabled, err = config.PackageGuardEnabled()
	require.ErrorContains(t, err, "expected a boolean")
	require.False(t, enabled)

	queryErr := errors.New("DConfig unavailable")
	query(dbus.Variant{}, queryErr)
	enabled, err = config.PackageGuardEnabled()
	require.ErrorIs(t, err, queryErr)
	require.False(t, enabled)
	manager.MockInterfaceManager.AssertExpectations(t)
}
