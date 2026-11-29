package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const freshConf = `# my rclone
[casaos-backup-nas2]
type = sftp
host = other

[casaos-backup-nas]
type = alias
remote = casaos-backup-nas-raw:backups

[casaos-backup-nas-raw]
type = drive
token = {"access_token":"new"}

[mine]
type = local
`

func TestTheDestinationInUseIsKeptWithTheRemoteUnderIt(t *testing.T) {
	kept, err := keepDestination([]byte(freshConf), "nas")
	require.NoError(t, err)
	assert.Equal(t, "[casaos-backup-nas]\ntype = alias\nremote = casaos-backup-nas-raw:backups\n\n"+
		"[casaos-backup-nas-raw]\ntype = drive\ntoken = {\"access_token\":\"new\"}\n\n", string(kept))

	_, err = keepDestination([]byte(freshConf), "gone")
	assert.Error(t, err)
}

func TestAKeptDestinationReplacesTheOldOneOfThatName(t *testing.T) {
	kept, err := keepDestination([]byte(freshConf), "nas")
	require.NoError(t, err)
	restored := "[casaos-backup-nas]\ntype = drive\ntoken = stale\n\n[old]\ntype = local\n"

	got := string(putDestinationBack([]byte(restored), kept))
	assert.Equal(t, "[old]\ntype = local\n\n"+string(kept), got)
	assert.NotContains(t, got, "stale")
}

func TestAKeptDestinationIsAddedWhenTheRestoredConfigDoesNotKnowIt(t *testing.T) {
	kept, err := keepDestination([]byte(freshConf), "nas2")
	require.NoError(t, err)
	restored := "[casaos-backup-usb]\ntype = local\n"

	got := string(putDestinationBack([]byte(restored), kept))
	assert.Equal(t, restored+"\n[casaos-backup-nas2]\ntype = sftp\nhost = other\n\n", got)
	assert.Equal(t, string(kept), string(putDestinationBack(nil, kept)))
}

func TestWindowsLineEndingsAreRead(t *testing.T) {
	kept, err := keepDestination([]byte("[casaos-backup-nas]\r\ntype = local\r\n"), "nas")
	require.NoError(t, err)
	assert.Equal(t, "[casaos-backup-nas]\ntype = local\n\n", string(kept))
}
