//go:build !linux

package modmanager

import (
	"syscall"

	"github.com/pkg/errors"

	"go.viam.com/rdk/logging"
)

func lookupModuleUser(username string) (*moduleUser, error) {
	return nil, errors.Errorf("cannot run module as user %q: running modules as another user is only supported on Linux", username)
}

func (u *moduleUser) sysProcAttr() *syscall.SysProcAttr {
	return nil
}

func (r *runAsModule) prepare(logging.Logger) error {
	return errors.New("running modules as another user is only supported on Linux")
}
