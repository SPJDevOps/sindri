package huggingface

import (
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
)

const casHash = "b10aa1dc71c61661de92280c41a188aabc47981739b785724a099945d8dc5ce4"

const oidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseRoute_ReadsEveryHubPathAndRefusesTheRest(t *testing.T) {
	tests := []struct {
		name string
		path string
		want route
		ok   bool
	}{
		{"FileOfAModel", "hf/hf-internal-testing/tiny-random-bert/resolve/main/config.json",
			route{kind: routeFile, repo: "hf", hfKind: model.HFModels, id: "hf-internal-testing/tiny-random-bert", rev: "main", path: "config.json"}, true},
		{"FileInSubdirectory", "hf/acme/w/resolve/abc/onnx/model.onnx",
			route{kind: routeFile, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "abc", path: "onnx/model.onnx"}, true},
		{"FileOfARootModel", "hf/gpt2/resolve/main/config.json",
			route{kind: routeFile, repo: "hf", hfKind: model.HFModels, id: "gpt2", rev: "main", path: "config.json"}, true},
		{"FileOfADataset", "hf/datasets/nyu-mll/glue/resolve/abc/cola/train.parquet",
			route{kind: routeFile, repo: "hf", hfKind: model.HFDatasets, id: "nyu-mll/glue", rev: "abc", path: "cola/train.parquet"}, true},
		{"RevisionWithEscapedSlash", "hf/acme/w/resolve/refs%2Fheads%2Fdev/a.txt",
			route{kind: routeFile, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "refs/heads/dev", path: "a.txt"}, true},
		{"EscapedSlashInAFileSegmentIsRefused", "hf/acme/w/resolve/main/a%2Fb", route{}, false},
		{"RepoInfo", "hf/api/models/acme/w", route{kind: routeRepoInfo, repo: "hf", hfKind: model.HFModels, id: "acme/w"}, true},
		{"RepoInfoOfARootDataset", "hf/api/datasets/squad", route{kind: routeRepoInfo, repo: "hf", hfKind: model.HFDatasets, id: "squad"}, true},
		{"Revision", "hf/api/models/acme/w/revision/main", route{kind: routeRevision, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"RevisionOfARootModel", "hf/api/models/gpt2/revision/main", route{kind: routeRevision, repo: "hf", hfKind: model.HFModels, id: "gpt2", rev: "main"}, true},
		{"Tree", "hf/api/models/acme/w/tree/main", route{kind: routeTree, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"TreeWithPath", "hf/api/datasets/acme/d/tree/abc/cola/deep", route{kind: routeTree, repo: "hf", hfKind: model.HFDatasets, id: "acme/d", rev: "abc", path: "cola/deep"}, true},
		{"TreePathNamedLikeAKeyword", "hf/api/models/gpt2/tree/main/revision/x", route{kind: routeTree, repo: "hf", hfKind: model.HFModels, id: "gpt2", rev: "main", path: "revision/x"}, true},
		{"PathsInfo", "hf/api/models/acme/w/paths-info/main", route{kind: routePathsInfo, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"Refs", "hf/api/models/acme/w/refs", route{kind: routeRefs, repo: "hf", hfKind: model.HFModels, id: "acme/w"}, true},
		{"RefsOfARootModel", "hf/api/models/gpt2/refs", route{kind: routeRefs, repo: "hf", hfKind: model.HFModels, id: "gpt2"}, true},
		{"Whoami", "hf/api/whoami-v2", route{kind: routeWhoami, repo: "hf"}, true},
		{"ValidateYAML", "hf/api/validate-yaml", route{kind: routeValidateYAML, repo: "hf"}, true},
		{"Create", "hf/api/repos/create", route{kind: routeCreate, repo: "hf"}, true},
		{"Preupload", "hf/api/models/acme/w/preupload/main", route{kind: routePreupload, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"Commit", "hf/api/models/acme/w/commit/main", route{kind: routeCommit, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"Branch", "hf/api/models/acme/w/branch/dev", route{kind: routeRefWrite, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "dev", word: "branch"}, true},
		{"Tag", "hf/api/models/acme/w/tag/v1", route{kind: routeRefWrite, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "v1", word: "tag"}, true},
		{"XetWriteToken", "hf/api/models/acme/w/xet-write-token/main", route{kind: routeXetToken, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main", word: "xet-write-token"}, true},
		{"XetReadToken", "hf/api/models/acme/w/xet-read-token/main", route{kind: routeXetToken, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main", word: "xet-read-token"}, true},
		{"LFSBatch", "hf/acme/w.git/info/lfs/objects/batch", route{kind: routeLFSBatch, repo: "hf", hfKind: model.HFModels, id: "acme/w"}, true},
		{"LFSBatchOfADataset", "hf/datasets/acme/d.git/info/lfs/objects/batch", route{kind: routeLFSBatch, repo: "hf", hfKind: model.HFDatasets, id: "acme/d"}, true},
		{"LFSVerify", "hf/acme/w.git/info/lfs/verify", route{kind: routeLFSVerify, repo: "hf", hfKind: model.HFModels, id: "acme/w"}, true},
		{"LFSVerifyOfADataset", "hf/datasets/acme/d.git/info/lfs/verify", route{kind: routeLFSVerify, repo: "hf", hfKind: model.HFDatasets, id: "acme/d"}, true},
		{"SignedSinglePut", "hf/lfs/objects/" + oidA, route{kind: routeLFSPut, repo: "hf", oid: oidA}, true},
		{"SignedPart", "hf/lfs/objects/" + oidA + "/parts/7", route{kind: routeLFSPart, repo: "hf", oid: oidA, part: 7}, true},
		{"SignedCompletion", "hf/lfs/objects/" + oidA + "/complete", route{kind: routeLFSComplete, repo: "hf", oid: oidA}, true},
		{"PartNumberZeroIsRefused", "hf/lfs/objects/" + oidA + "/parts/0", route{}, false},
		{"PartNumberPastTheS3LimitIsRefused", "hf/lfs/objects/" + oidA + "/parts/10001", route{}, false},
		{"PartNumberWithALeadingZeroIsRefused", "hf/lfs/objects/" + oidA + "/parts/07", route{}, false},
		{"OIDInUppercaseIsRefused", "hf/lfs/objects/" + strings.ToUpper(oidA), route{}, false},
		{"ShortOIDIsRefused", "hf/lfs/objects/abc", route{}, false},
		{"UnknownLFSPathIsRefused", "hf/lfs/objects/" + oidA + "/other", route{}, false},
		{"CASXorb", "hf/cas/v1/xorbs/default/" + casHash, route{kind: routeCASXorb, repo: "hf", hash: casHash}, true},
		{"CASChunk", "hf/cas/v1/chunks/default/" + casHash, route{kind: routeCASChunk, repo: "hf", hash: casHash}, true},
		{"CASChunkMerkleDB", "hf/cas/v1/chunks/default-merkledb/" + casHash, route{kind: routeCASChunk, repo: "hf", hash: casHash}, true},
		{"CASXorbGrant", "hf/cas/v1/xorb-grants/default/" + casHash, route{kind: routeCASGrant, repo: "hf", hash: casHash}, true},
		{"CASXorbCommitGrant", "hf/cas/v1/xorb-commits/default/" + casHash + "/grant/g1", route{kind: routeCASGrant, repo: "hf", hash: casHash}, true},
		{"CASBadHashIsRefused", "hf/cas/v1/xorbs/default/abc", route{}, false},
		{"CASUppercaseHashIsRefused", "hf/cas/v1/xorbs/default/" + strings.ToUpper(casHash), route{}, false},
		{"CASOtherNamespaceIsRefused", "hf/cas/v1/xorbs/other/" + casHash, route{}, false},
		{"CASExtraSegmentIsRefused", "hf/cas/v1/xorbs/default/" + casHash + "/x", route{}, false},
		{"CASShardV1", "hf/cas/v1/shards", route{kind: routeCASShard, repo: "hf", version: 1}, true},
		{"CASShardV2", "hf/cas/v2/shards", route{kind: routeCASShard, repo: "hf", version: 2}, true},
		{"CASShardV3IsRefused", "hf/cas/v3/shards", route{}, false},
		{"CASShardExtraSegmentIsRefused", "hf/cas/v1/shards/x", route{}, false},
		{"CASV2XorbIsRefused", "hf/cas/v2/xorbs/default/" + casHash, route{}, false},
		{"CASWithoutVersionIsRefused", "hf/cas/xorbs/default/" + casHash, route{}, false},
		{"UnknownAPI", "hf/api/agent-harnesses", route{}, false},
		{"Spaces", "hf/api/spaces/acme/w", route{}, false},
		{"AKeywordAfterAnIDWithAKeywordArgumentIsTheRevision", "hf/api/models/acme/revision/refs", route{kind: routeRevision, repo: "hf", hfKind: model.HFModels, id: "acme", rev: "refs"}, true},
		{"RefsOfARootModel", "hf/api/models/acme/refs", route{kind: routeRefs, repo: "hf", hfKind: model.HFModels, id: "acme"}, true},
		{"RepoNamedLikeAKeywordParsesAndIsRefusedAsAnID", "hf/api/models/acme/revision", route{kind: routeRepoInfo, repo: "hf", hfKind: model.HFModels, id: "acme/revision"}, true},
		{"Commits", "hf/api/models/acme/w/commits/main", route{kind: routeCommits, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "main"}, true},
		{"CommitsOfADatasetAtAnEscapedRef", "hf/api/datasets/acme/w/commits/refs%2Fheads%2Fdev", route{kind: routeCommits, repo: "hf", hfKind: model.HFDatasets, id: "acme/w", rev: "refs/heads/dev"}, true},
		{"CommitsNeedARevision", "hf/api/models/acme/w/commits", route{}, false},
		{"CommitsOfARootModelAreNotServed", "hf/api/models/gpt2/commits/main", route{}, false},
		{"AnIDNamedCommitsIsStillReadable", "hf/api/models/acme/commits", route{kind: routeRepoInfo, repo: "hf", hfKind: model.HFModels, id: "acme/commits"}, true},
		{"RefsOfAnIDNamedCommits", "hf/api/models/acme/commits/refs", route{kind: routeRefs, repo: "hf", hfKind: model.HFModels, id: "acme/commits"}, true},
		{"TreeOfAnIDNamedCommits", "hf/api/models/acme/commits/tree/main", route{kind: routeTree, repo: "hf", hfKind: model.HFModels, id: "acme/commits", rev: "main"}, true},
		{"CommitsOfAnIDNamedCommits", "hf/api/models/acme/commits/commits/main", route{kind: routeCommits, repo: "hf", hfKind: model.HFModels, id: "acme/commits", rev: "main"}, true},
		{"PullRequestRefIsRefused", "hf/api/models/acme/w/revision/refs%2Fpr%2F1", route{}, false},
		{"PullRequestRefInAFileURLIsRefused", "hf/acme/w/resolve/refs%2Fpr%2F1/a.txt", route{}, false},
		{"HeadsRefIsServed", "hf/acme/w/resolve/refs%2Fheads%2Fdev/a.txt", route{kind: routeFile, repo: "hf", hfKind: model.HFModels, id: "acme/w", rev: "refs/heads/dev", path: "a.txt"}, true},
		{"EscapeInRepositoryRefused", "h%2Ff/api/whoami-v2", route{}, false},
		{"EscapeInIDRefused", "hf/api/models/ac%2Fme/revision/main", route{}, false},
		{"EmptySegment", "hf/api/models//w", route{}, false},
		{"TrailingSlash", "hf/api/models/acme/w/", route{}, false},
		{"RepositoryAlone", "hf", route{}, false},
		{"TooManyIDSegments", "hf/api/models/a/b/c", route{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRoute(tt.path)
			if ok != tt.ok {
				t.Fatalf("parseRoute(%q) ok = %v, want %v (route %+v)", tt.path, ok, tt.ok, got)
			}
			if ok && got != tt.want {
				t.Errorf("parseRoute(%q) = %+v, want %+v", tt.path, got, tt.want)
			}
		})
	}
}
