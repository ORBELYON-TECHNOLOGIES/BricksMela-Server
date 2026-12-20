package app_test

import (
	"os"
	"path/filepath"
	"testing"
)

// The two apps live outside this module, and three tests here read their
// source: the API client of each app and the recorded answers their own tests
// decode. Beside a working copy of the apps they are found without any
// setting: in ../frontend, or, when the server and the apps are separate
// repositories, in ../BricksMela-App (the public app in app/, the Super Admin
// app in admin/). BM_APP_DIR and BM_ADMIN_DIR name them anywhere else. With
// no app source to read, those tests are skipped and say so.

// publicAppFile is the path of a file of the public app's project.
func publicAppFile(t *testing.T, rel string) string {
	t.Helper()
	root := clientRoot(t, "BM_APP_DIR", "packages/bm_api", "../../../frontend", "../../../BricksMela-App/app")
	return filepath.Join(root, filepath.FromSlash(rel))
}

// adminAppFile is the path of a file of the Super Admin app's project.
func adminAppFile(t *testing.T, rel string) string {
	t.Helper()
	root := clientRoot(t, "BM_ADMIN_DIR", "apps/bricksmela_admin", "../../../frontend", "../../../BricksMela-App/admin")
	return filepath.Join(root, filepath.FromSlash(rel))
}

// clientRoot finds a project by the folder every copy of it has. A folder
// named in the environment must be right: a wrong one fails the test.
func clientRoot(t *testing.T, env, marker string, beside ...string) string {
	t.Helper()
	has := func(dir string) bool {
		st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(marker)))
		return err == nil && st.IsDir()
	}
	if dir := os.Getenv(env); dir != "" {
		if !has(dir) {
			t.Fatalf("%s=%s has no %s folder", env, dir, marker)
		}
		return dir
	}
	for _, dir := range beside {
		if has(dir) {
			return dir
		}
	}
	t.Skipf("the app's source is not beside this repository: set %s to the folder that holds %s to run this test", env, marker)
	return ""
}
