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
// in production, so it must not cost paths times folders. It compares how the
// time grows rather than holding to a wall-clock limit, so a slow runner or the
// race detector cannot fail it: four times the input costs about four times as
// much when linear, and about sixteen times when quadratic.
func TestApplyHFOps_DeletingManyFoldersFromAHugeTreeIsLinear(t *testing.T) {
	build := func(dirs int) ([]string, []string) {
		var base, folders []string
		for d := range dirs {
			folders = append(folders, fmt.Sprintf("dir%d/", d))
			for f := range 40 {
				base = append(base, fmt.Sprintf("dir%d/sub/file%d", d, f))
			}
		}
		return append(base, "keep.txt"), folders
	}
	// The fastest of three runs, so one scheduling hiccup does not decide.
	fastest := func(dirs int) time.Duration {
		best := time.Duration(1<<63 - 1)
		for range 3 {
			base, folders := build(dirs)
			tree := hfTree(base...)
			start := time.Now()
			got := applyHFOps(tree, nil, nil, folders)
			best = min(best, time.Since(start))
			if want := []string{"keep.txt"}; !slices.Equal(hfPaths(got), want) {
				t.Fatalf("tree = %v, want %v", hfPaths(got), want)
			}
		}
		return best
	}
	small, large := fastest(1250), fastest(5000)
	ratio := float64(large) / float64(max(small, time.Microsecond))
	t.Logf("1,250 folders: %v; 5,000 folders: %v; ratio %.1f", small, large, ratio)
	if ratio > 9 {
		t.Errorf("4x the paths and folders took %.1fx as long (%v against %v): not linear", ratio, large, small)
	}
}
