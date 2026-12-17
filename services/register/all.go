// Package register registers all services
package register

import (
	// register services.
	_ "go.viam.com/rdk/services/baseremotecontrol/register"
	_ "go.viam.com/rdk/services/chatmodel/register"
	_ "go.viam.com/rdk/services/datamanager/register"
	_ "go.viam.com/rdk/services/discovery/register"
	_ "go.viam.com/rdk/services/generic/register"
	_ "go.viam.com/rdk/services/shell/register"
	_ "go.viam.com/rdk/services/slam/register"
	_ "go.viam.com/rdk/services/statemachine/register"
	_ "go.viam.com/rdk/services/task/register"
	_ "go.viam.com/rdk/services/video/register"
	_ "go.viam.com/rdk/services/vision/register"
	_ "go.viam.com/rdk/services/worldstatestore/register"
)
