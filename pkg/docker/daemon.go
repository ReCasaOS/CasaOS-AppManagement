package docker

import (
	"context"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
)

func IsDaemonRunning() bool {
	cli, err := engine.Docker.Client()
	if err != nil {
		return false
	}
	defer cli.Close()

	_, err = cli.Ping(context.Background())
	return err == nil
}

func CurrentArchitecture() (string, error) {
	cli, err := engine.Docker.Client()
	if err != nil {
		return "", err
	}
	defer cli.Close()

	ver, err := cli.ServerVersion(context.Background())
	if err != nil {
		return "", err
	}

	return ver.Arch, nil
}
