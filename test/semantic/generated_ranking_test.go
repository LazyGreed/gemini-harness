package semantic_test

import (
	"context"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func TestSymbolsInPathRanksGeneratedFilesLast(t *testing.T) {
	root := t.TempDir()

	// Generated files sort alphabetically before internal/ and src/.
	writeRepoFile(t, root, "aaa/user.pb.go", `package aaa

type User struct {
	ID string
}

func NewUser() *User {
	return &User{}
}
`)
	writeRepoFile(t, root, "aab/user_mock.go", `package aab

type UserMock struct{}
`)
	writeRepoFile(t, root, "aac/user.generated.ts", `export interface UserPayload {
  id: string;
}
`)
	writeRepoFile(t, root, "aad/user_pb2.py", `class UserProto:
    pass
`)
	writeRepoFile(t, root, "internal/user/service.go", `package user

type UserService struct{}

func UserLookup() {}
`)
	writeRepoFile(t, root, "src/user.ts", `export function userHandler() {}
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// Non-empty query: real source matches (even prefix matches) must precede generated exact/prefix matches,
	// while generated stubs remain returned when limit allows.
	syms := idx.SymbolsInPath("User", "", "", 20)
	if len(syms) == 0 {
		t.Fatalf("expected matching symbols")
	}
	firstGen := -1
	lastReal := -1
	seenGen := map[string]bool{}
	for i, s := range syms {
		switch s.File {
		case "aaa/user.pb.go", "aab/user_mock.go", "aac/user.generated.ts", "aad/user_pb2.py":
			seenGen[s.File] = true
			if firstGen == -1 {
				firstGen = i
			}
		default:
			lastReal = i
		}
	}
	if lastReal < 0 {
		t.Fatalf("expected real source symbols in results: %+v", syms)
	}
	if len(seenGen) != 4 {
		t.Fatalf("expected all 4 generated files retained in results, got %v from %+v", seenGen, syms)
	}
	if firstGen <= lastReal {
		t.Fatalf("expected all real source symbols before generated symbols (lastReal=%d, firstGen=%d): %+v", lastReal, firstGen, syms)
	}

	// Tight limit must return real source symbols first without generated stubs crowding them out.
	top := idx.SymbolsInPath("User", "", "", 2)
	if len(top) != 2 {
		t.Fatalf("expected 2 results, got %+v", top)
	}
	for _, s := range top {
		if s.File != "internal/user/service.go" && s.File != "src/user.ts" {
			t.Fatalf("expected real source symbol in top 2, got %+v", top)
		}
	}

	// Empty query listing must also keep generated files last while retaining them.
	all := idx.SymbolsInPath("", "", "", 50)
	firstGen = -1
	lastReal = -1
	for i, s := range all {
		switch s.File {
		case "aaa/user.pb.go", "aab/user_mock.go", "aac/user.generated.ts", "aad/user_pb2.py":
			if firstGen == -1 {
				firstGen = i
			}
		default:
			lastReal = i
		}
	}
	if lastReal < 0 || firstGen <= lastReal {
		t.Fatalf("expected empty-query listing to rank generated symbols last (lastReal=%d, firstGen=%d): %+v", lastReal, firstGen, all)
	}
}
