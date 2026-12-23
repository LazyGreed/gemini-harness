package devtools_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRepoMapRanksGeneratedFilesLastWithoutHidingThem(t *testing.T) {
	dir := t.TempDir()

	// Generated files sort alphabetically before src/ and internal/.
	testutil.WriteFile(t, filepath.Join(dir, "aaa_api.pb.go"), "package gen\ntype ApiStub struct{}\n")
	testutil.WriteFile(t, filepath.Join(dir, "aab_service_grpc.pb.go"), "package gen\nfunc RegisterStub() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "aac_client.generated.ts"), "export class GeneratedClient {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "aad_types_pb2.py"), "class ProtoMessage:\n    pass\n")
	testutil.WriteFile(t, filepath.Join(dir, "aae_bundle.min.js"), "function minifiedStub() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "zz_generated.deepcopy.go"), "package gen\nfunc DeepCopyInto() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "tests", "helper_test.go"), "package tests\nfunc TestHelper() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "internal", "service.go"), "package internal\nfunc RunService() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "src", "app.ts"), "export function startApp() {}\n")

	// Under a tight budget, real source files must win over generated stubs and tests.
	tight, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{MaxFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !tight.Truncated || tight.Files != 2 {
		t.Fatalf("expected truncated 2-file map, got %+v", tight)
	}
	if !strings.Contains(tight.Map, "internal/service.go") || !strings.Contains(tight.Map, "src/app.ts") {
		t.Fatalf("expected real source files to fill tight budget:\n%s", tight.Map)
	}
	for _, gen := range []string{".pb.go", ".generated.ts", "_pb2.py", ".min.js", "zz_generated."} {
		if strings.Contains(tight.Map, gen) {
			t.Fatalf("generated file matching %q displaced primary source:\n%s", gen, tight.Map)
		}
	}

	// With enough budget, generated files must still be returned, ranked after tests and real sources.
	full, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{MaxFiles: 50, MaxChars: 50000})
	if err != nil {
		t.Fatal(err)
	}
	if full.Files != 9 {
		t.Fatalf("expected all 9 files retained, got %d:\n%s", full.Files, full.Map)
	}
	srcIdx := strings.Index(full.Map, "internal/service.go")
	testIdx := strings.Index(full.Map, "tests/helper_test.go")
	if srcIdx < 0 || testIdx < 0 || srcIdx > testIdx {
		t.Fatalf("expected real source before test file:\n%s", full.Map)
	}
	for _, gen := range []string{
		"aaa_api.pb.go",
		"aab_service_grpc.pb.go",
		"aac_client.generated.ts",
		"aad_types_pb2.py",
		"aae_bundle.min.js",
		"zz_generated.deepcopy.go",
	} {
		genIdx := strings.Index(full.Map, gen)
		if genIdx < 0 {
			t.Fatalf("expected generated file %q to remain searchable:\n%s", gen, full.Map)
		}
		if genIdx < testIdx {
			t.Fatalf("expected generated file %q after test and source files:\n%s", gen, full.Map)
		}
	}
}
