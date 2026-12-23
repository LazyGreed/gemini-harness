package hostpath

import "strings"

var generatedFileSuffixes = []string{
	".pb.go",
	"_grpc.pb.go",
	".pb.gw.go",
	".pb.validate.go",
	"_mock.go",
	".mock.go",
	"_gen.go",
	".gen.go",
	"_easyjson.go",
	"_enumer.go",
	".generated.go",
	".generated.ts",
	".generated.tsx",
	".generated.js",
	".generated.jsx",
	".generated.mjs",
	".generated.cjs",
	".generated.cs",
	".generated.py",
	"_pb2.py",
	"_pb2.pyi",
	"_pb2_grpc.py",
	".pb.cc",
	".pb.h",
	".grpc.pb.cc",
	".grpc.pb.h",
	".g.cs",
	".designer.cs",
	".g.dart",
	".freezed.dart",
	".gr.dart",
	".min.js",
	".min.mjs",
	".min.cjs",
	".min.css",
	".bundle.js",
}

// IsGeneratedPath reports whether path matches common machine-generated source
// or minified asset naming conventions (e.g., protobuf, mock, codegen, minified).
// Callers should use it to down-rank generated files rather than hide them.
func IsGeneratedPath(path string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	parts := strings.Split(normalized, "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "__generated__" {
			return true
		}
	}
	base := parts[len(parts)-1]
	if base == "" {
		return false
	}
	if strings.HasPrefix(base, "zz_generated.") {
		return true
	}
	for _, suffix := range generatedFileSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}
