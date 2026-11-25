// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/docker-test-fixtures.yml. It is parsed by Semgrep
// and never compiled.

package fixture

func TestInlineProject(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		// ruleid: docker-test-project-fixture
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func helperThatInlinesProject(t *testing.T) string {
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		// ruleid: docker-test-project-fixture
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetectRecognizesDockerFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		// ok: docker-test-project-fixture
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func dockerProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		// ok: docker-test-project-fixture
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSingleFile(t *testing.T) {
	dir := t.TempDir()
	// A write outside the loop over both fixture names is not this rule's business.
	// ok: docker-test-project-fixture
	if err := os.WriteFile(filepath.Join(dir, dockerfileName), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOtherLoop(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"compose.yml", "compose.override.yml"} {
		// ok: docker-test-project-fixture
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
