package registry

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func hfTree(paths ...string) []HFFile {
	out := make([]HFFile, len(paths))
	for i, p := range paths {
		out[i] = HFFile{Path: p}
	}
	return out
}

func hfPaths(files []HFFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

func TestApplyHFOps_DeletedFoldersRemoveWhatIsUnderThemAndNothingElse(t *testing.T) {
	tests := []struct {
		name    string
		base    []string
		folders []string
		want    []string
	}{
		{"OneFolder", []string{"a/x", "a/y/z", "b/x"}, []string{"a/"}, []string{"b/x"}},
		{"WithoutATrailingSlash", []string{"a/x", "b/x"}, []string{"a"}, []string{"b/x"}},
		{"ANestedFolderOnly", []string{"a/x", "a/y/z", "a/y/w"}, []string{"a/y/"}, []string{"a/x"}},
		{"APrefixOfAnotherNameIsNotTheFolder", []string{"ab/x", "a/x", "a.txt"}, []string{"a/"}, []string{"a.txt", "ab/x"}},
		{"AFileNamedLikeTheFolderStays", []string{"a", "a/x"}, []string{"a/"}, []string{"a"}},
		{"TwoFoldersOneInsideTheOther", []string{"a/b/c", "a/d", "e"}, []string{"a/b/", "a/"}, []string{"e"}},
		{"NoFolders", []string{"a/x"}, nil, []string{"a/x"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hfPaths(applyHFOps(hfTree(tc.base...), nil, nil, tc.folders))
			if !slices.Equal(got, tc.want) {
				t.Errorf("tree = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestApplyHFOps_DeletingManyFoldersFromAHugeTreeIsLinear holds the package lock
// in production, so it must not cost paths times folders.
func TestApplyHFOps_DeletingManyFoldersFromAHugeTreeIsLinear(t *testing.T) {
	var base []string
	var folders []string
	for d := range 5000 {
		folders = append(folders, fmt.Sprintf("dir%d/", d))
		for f := range 40 {
			base = append(base, fmt.Sprintf("dir%d/sub/file%d", d, f))
		}
	}
	base = append(base, "keep.txt")
	start := time.Now()
	got := applyHFOps(hfTree(base...), nil, nil, folders)
	if took := time.Since(start); took > time.Second {
		t.Errorf("200,000 paths and 5,000 folders took %v", took)
	}
	if want := []string{"keep.txt"}; !slices.Equal(hfPaths(got), want) {
		t.Errorf("tree = %v, want %v", hfPaths(got), want)
	}
}
