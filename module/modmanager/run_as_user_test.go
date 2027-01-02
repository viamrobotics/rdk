package modmanager

import (
	"path/filepath"
	"testing"

	"go.viam.com/test"
)

func TestRunAsModuleTranslate(t *testing.T) {
	layout := &runAsModule{
		user:       &moduleUser{name: "viam", homeDir: "/home/viam"},
		dir:        "/run-as/robot/mod",
		sourceRoot: "/root/.viam/packages/data/module/acme-mod-1",
	}
	test.That(t, layout.translate("/root/.viam/packages/data/module/acme-mod-1/bin/run"),
		test.ShouldEqual, filepath.FromSlash("/run-as/robot/mod/package/bin/run"))
	test.That(t, layout.translate("/root/.viam/packages/data/module/acme-mod-1"),
		test.ShouldEqual, filepath.FromSlash("/run-as/robot/mod/package"))
	test.That(t, layout.translate("/root/.viam/packages/data/module/acme-mod-10/bin/run"),
		test.ShouldEqual, "/root/.viam/packages/data/module/acme-mod-10/bin/run")
	test.That(t, layout.translate("/usr/bin/python3"), test.ShouldEqual, "/usr/bin/python3")

	unmanaged := &runAsModule{user: layout.user, dir: layout.dir}
	test.That(t, unmanaged.translate("/home/dev/mod/run"), test.ShouldEqual, "/home/dev/mod/run")
}

func TestRunAsModuleEnvironment(t *testing.T) {
	layout := &runAsModule{
		user:       &moduleUser{name: "viam", homeDir: "/home/viam"},
		dir:        "/run-as/robot/mod",
		sourceRoot: "/pkgs/acme-mod-1",
	}
	original := map[string]string{
		"VIAM_MODULE_ROOT": "/pkgs/acme-mod-1",
		"VIAM_MODULE_DATA": "/root/.viam/module-data/robot/mod",
		"VIAM_MODULE_NAME": "mod",
		"HOME":             "/custom/home",
	}
	env := layout.environment(original, map[string]string{"HOME": "/custom/home"})

	test.That(t, env["VIAM_MODULE_ROOT"], test.ShouldEqual, filepath.FromSlash("/run-as/robot/mod/package"))
	test.That(t, env["VIAM_MODULE_DATA"], test.ShouldEqual, filepath.FromSlash("/run-as/robot/mod/data"))
	test.That(t, env["VIAM_MODULE_NAME"], test.ShouldEqual, "mod")
	test.That(t, env["USER"], test.ShouldEqual, "viam")
	test.That(t, env["LOGNAME"], test.ShouldEqual, "viam")
	test.That(t, env["HOME"], test.ShouldEqual, "/custom/home")
	test.That(t, original["VIAM_MODULE_ROOT"], test.ShouldEqual, "/pkgs/acme-mod-1")

	env = layout.environment(map[string]string{}, nil)
	test.That(t, env["HOME"], test.ShouldEqual, "/home/viam")
}
