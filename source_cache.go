package evergreen

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"path"
	"strconv"
	"time"
)

const (
	// SourceCacheClaimsCollection holds the claims that let only one producer per key save a source cache artifact.
	SourceCacheClaimsCollection = "source_cache_claims"

	// SourceCacheClaimTTL only bounds a producer that vanished mid-save: successful saves take
	// about 25 seconds at p99, so this covers them several times over; a slower save only costs
	// overlap because uploads are create-only.
	SourceCacheClaimTTL = 2 * time.Minute

	// SourceCachePrefix is the top-level S3 key prefix for source cache artifacts.
	SourceCachePrefix = "source_cache/v1"

	// SourceCacheBaseNamespace holds artifacts produced from a repo's own revisions.
	SourceCacheBaseNamespace = "base"

	// SourceCachePRNamespace holds artifacts produced from unreviewed code, so the
	// credentials handed to a PR task can deny writes to the base namespace.
	SourceCachePRNamespace = "pr"

	// SourceCacheCLINamespace holds artifacts produced by CLI patches, so a patch
	// cannot pre-populate the base namespace before mainline builds a commit.
	SourceCacheCLINamespace = "cli"

	// SourceCacheExternalID is the fixed external ID for source cache role assumptions.
	SourceCacheExternalID = "source-cache:"

	// SourceCacheArchiveSuffix is the object key extension of every source cache artifact.
	SourceCacheArchiveSuffix = ".tgz"
)

// SourceCacheTenantPrefix returns the key prefix holding one tenant's artifacts
// across every namespace.
func SourceCacheTenantPrefix(tenant, owner, repo string) string {
	return path.Join(SourceCachePrefix, tenant, owner, repo)
}

// SourceCacheNamespacePrefix returns the key prefix holding a tenant's artifacts
// for one namespace.
func SourceCacheNamespacePrefix(tenant, owner, repo, namespace string) string {
	return path.Join(SourceCacheTenantPrefix(tenant, owner, repo), namespace)
}

// SourceCacheObjectKey returns the S3 object key holding one revision's artifact.
func SourceCacheObjectKey(tenant, owner, repo, namespace, branch, revision string, cloneDepth int, recurseSubmodules bool) string {
	key := SourceCacheKeyHash(tenant, owner, repo, namespace, branch, revision, cloneDepth, recurseSubmodules)
	return path.Join(SourceCacheNamespacePrefix(tenant, owner, repo, namespace), revision, key+SourceCacheArchiveSuffix)
}

// SourceCacheClaimID returns the save claim id for the key in the given bucket; separate buckets need separate claims even for the same repo and revision.
func SourceCacheClaimID(bucketName, key string) string {
	return path.Join(bucketName, key)
}

// SourceCacheKeyHash returns the content hash folded into a revision's object key.
func SourceCacheKeyHash(tenant, owner, repo, namespace, branch, revision string, cloneDepth int, recurseSubmodules bool) string {
	// A PR artifact is pinned to the PR head, so the branch would only fragment its key.
	if namespace == SourceCachePRNamespace {
		branch = ""
	}
	expansions := []string{tenant, namespace, owner, repo, branch, revision, strconv.Itoa(cloneDepth), strconv.FormatBool(recurseSubmodules)}
	return sourceCacheHash(expansions)
}

// sourceCacheHash hashes the key inputs the way the agent's computeCacheKey hashes
// an expansion list with no key files and preserveSymlinks set.
func sourceCacheHash(expansions []string) string {
	h := sha256.New()
	writeUint64 := func(n int) {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(n))
		h.Write(buf[:])
	}
	writeUint64(0)
	writeUint64(len(expansions))
	for _, value := range expansions {
		writeUint64(len(value))
		h.Write([]byte(value))
	}
	h.Write([]byte{1})
	return hex.EncodeToString(h.Sum(nil))
}
