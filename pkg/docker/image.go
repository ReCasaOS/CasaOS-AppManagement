/*
credit: https://github.com/containrrr/watchtower
*/
package docker

import (
	"context"
	"io"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/docker/docker/api/types"
)

func Image(ctx context.Context, e engine.Engine, imageName string) (*types.ImageInspect, error) {
	cli, err := e.Client()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	imageInfo, _, err := cli.ImageInspectWithRaw(ctx, imageName)
	if err != nil {
		return nil, err
	}

	return &imageInfo, nil
}

func PullImage(ctx context.Context, e engine.Engine, imageName string, handleOut func(io.ReadCloser)) error {
	cli, err := e.Client()
	if err != nil {
		return err
	}
	defer cli.Close()

	opts, err := GetPullOptions(imageName)
	if err != nil {
		return err
	}

	out, err := cli.ImagePull(ctx, imageName, opts)
	if err != nil {
		return err
	}
	defer out.Close()

	if handleOut != nil {
		handleOut(out)
	} else {
		if _, err := io.ReadAll(out); err != nil {
			return err
		}
	}

	return nil
}
