package command

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/utility"
	"github.com/klauspost/pgzip"
	"github.com/mongodb/grip/logging"
	"github.com/pkg/errors"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindArchiveContents(t *testing.T) {
	ctx := t.Context()

	thisDir := testutil.GetDirectoryOfFile()
	t.Run("FindsFiles", func(t *testing.T) {
		entries, err := os.ReadDir(thisDir)
		require.NoError(t, err)

		expectedFiles := map[string]bool{}
		expectedFileSize := 0
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".go") {
				expectedFiles[entry.Name()] = false
				info, err := entry.Info()
				require.NoError(t, err)
				expectedFileSize += int(info.Size())
			}
		}
		assert.NotEmpty(t, expectedFiles)

		foundFiles, totalSize, err := findArchiveContents(ctx, thisDir, []string{"*.go"}, nil)
		require.NoError(t, err)
		assert.Equal(t, expectedFileSize, totalSize)
		assert.Equal(t, len(foundFiles), len(expectedFiles))

		for _, foundFile := range foundFiles {
			pathRelativeToDir, err := filepath.Rel(thisDir, foundFile.path)
			require.NoError(t, err)
			_, ok := expectedFiles[pathRelativeToDir]
			if assert.True(t, ok, "unexpected file '%s' found", pathRelativeToDir) {
				expectedFiles[pathRelativeToDir] = true
			}
		}

		for filename, found := range expectedFiles {
			assert.True(t, found, "expected file '%s' not found", filename)
		}
	})
	t.Run("DeduplicatesFiles", func(t *testing.T) {
		entries, err := os.ReadDir(thisDir)
		require.NoError(t, err)

		expectedFiles := map[string]bool{}
		expectedFileSize := 0
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".go") {
				expectedFiles[entry.Name()] = false
				info, err := entry.Info()
				require.NoError(t, err)
				expectedFileSize += int(info.Size())
			}
		}
		assert.NotEmpty(t, expectedFiles)

		foundFiles, totalSize, err := findArchiveContents(ctx, thisDir, []string{"*.go", "*.go"}, nil)
		require.NoError(t, err)
		assert.Equal(t, expectedFileSize, totalSize)

		for _, foundFile := range foundFiles {
			pathRelativeToDir, err := filepath.Rel(thisDir, foundFile.path)
			require.NoError(t, err)
			found, ok := expectedFiles[pathRelativeToDir]
			if assert.True(t, ok, "unexpected file '%s' found", pathRelativeToDir) {
				expectedFiles[pathRelativeToDir] = true
			}
			assert.False(t, found, "found file '%s' multiple times", pathRelativeToDir)
		}

		for filename, found := range expectedFiles {
			assert.True(t, found, "expected file '%s' not found", filename)
		}
	})

	t.Run("MalformedPatternErrors", func(t *testing.T) {
		foundFiles, _, err := findArchiveContents(ctx, thisDir, []string{"[*.go"}, nil)
		assert.ErrorContains(t, err, filepath.ErrBadPattern.Error())
		assert.Empty(t, foundFiles)
	})
}

// getDirectoryOfFile returns the directory of the file of the calling function.
func getDirectoryOfFile() string {
	_, file, _, _ := runtime.Caller(1)

	return filepath.Dir(file)
}

// tarGzReader returns a file, gzip reader, and tar reader for the given path.
// The tar reader wraps the gzip reader, which wraps the file.
func tarGzReader(path string) (f, gz io.ReadCloser, tarReader *tar.Reader, err error) {
	f, err = os.Open(path)
	if err != nil {
		return nil, nil, nil, errors.Wrapf(err, "opening file '%s'", path)
	}
	gz, err = pgzip.NewReader(f)
	if err != nil {
		defer f.Close()
		return nil, nil, nil, errors.Wrap(err, "initializing gzip reader")
	}
	tarReader = tar.NewReader(gz)
	return f, gz, tarReader, nil
}

func TestArchiveExtract(t *testing.T) {
	Convey("After extracting a tarball", t, func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		testDir := getDirectoryOfFile()
		outputDir := t.TempDir()

		f, gz, tarReader, err := tarGzReader(filepath.Join(testDir, "testdata", "archive", "artifacts.tar.gz"))
		require.NoError(t, err)
		defer f.Close()
		defer gz.Close()

		_, err = extractTarballArchive(ctx, tarReader, outputDir, []string{}, false)
		So(err, ShouldBeNil)

		Convey("extracted data should match the archive contents", func() {
			f, err := os.Open(filepath.Join(outputDir, "artifacts", "dir1", "dir2", "testfile.txt"))
			So(err, ShouldBeNil)
			defer f.Close()
			data, err := io.ReadAll(f)
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, "test\n")
		})
	})
}

func TestBuildArchive(t *testing.T) {
	Convey("Making an archive should not return an error", t, func() {
		testDir := getDirectoryOfFile()
		logger := logging.NewGrip("test.archive")

		for testCase, makeTarGzWriter := range map[string]func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error){
			"Gzip": func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error) {
				return tarGzWriter(outputFile, false)
			},
			"ParallelGzip": func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error) {
				return tarGzWriter(outputFile, true)
			},
		} {
			Convey(fmt.Sprintf("with %s implementation", testCase), func() {
				outputFile, err := os.CreateTemp("", "artifacts_test_out.tar.gz")
				require.NoError(t, err)
				defer func() {
					assert.NoError(t, os.RemoveAll(outputFile.Name()))
				}()
				require.NoError(t, outputFile.Close())

				f, gz, tarWriter, err := makeTarGzWriter(outputFile.Name())
				require.NoError(t, err)
				defer f.Close()
				defer gz.Close()
				defer tarWriter.Close()
				includes := []string{"artifacts/dir1/**"}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rootPath := filepath.Join(testDir, "testdata", "archive", "artifacts_in")
				pathsToAdd, _, err := findArchiveContents(ctx, rootPath, includes, []string{})
				require.NoError(t, err)
				excludes := []string{"*.pdb"}
				_, err = buildArchive(ctx, buildArchiveOptions{
					tarWriter: tarWriter,
					rootPath:  rootPath,
					paths:     pathsToAdd,
					excludes:  excludes,
					logger:    logger,
				})
				So(err, ShouldBeNil)
			})
		}
	})
}

func TestBuildArchiveVerbose(t *testing.T) {
	testDir := getDirectoryOfFile()
	logger := logging.NewGrip("test.archive")

	outputFile, err := os.CreateTemp("", "artifacts_test_verbose.tar.gz")
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, os.RemoveAll(outputFile.Name()))
	}()
	require.NoError(t, outputFile.Close())

	f, gz, tarWriter, err := tarGzWriter(outputFile.Name(), false)
	require.NoError(t, err)
	defer f.Close()
	defer gz.Close()
	defer tarWriter.Close()

	ctx := t.Context()
	rootPath := filepath.Join(testDir, "testdata", "archive", "artifacts_in")
	pathsToAdd, _, err := findArchiveContents(ctx, rootPath, []string{"dir1/**"}, []string{})
	require.NoError(t, err)

	numFiles, err := buildArchive(ctx, buildArchiveOptions{
		tarWriter: tarWriter,
		rootPath:  rootPath,
		paths:     pathsToAdd,
		excludes:  []string{"*.pdb"},
		logger:    logger,
		verbose:   true,
	})
	require.NoError(t, err)
	assert.Greater(t, numFiles, 0)
}

// collectTarHeaders reads every entry from a gzipped tarball into a map keyed
// by header name, so tests can assert on typeflags and link targets directly.
func collectTarHeaders(t *testing.T, path string) map[string]*tar.Header {
	f, gz, tarReader, err := tarGzReader(path)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, gz.Close())
		assert.NoError(t, f.Close())
	})

	headers := map[string]*tar.Header{}
	for {
		hdr, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		headers[hdr.Name] = hdr
	}
	return headers
}

func TestBuildArchivePreserveSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink preservation is not supported on Windows")
	}
	logger := logging.NewGrip("test.archive")
	ctx := t.Context()

	// A directory with a regular file, a relative symlink to it, a symlink to a
	// subdirectory, and a broken symlink.
	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("hello"), 0644))
	require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")))
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "subdir"), 0755))
	require.NoError(t, os.Symlink("subdir", filepath.Join(srcDir, "dirlink")))
	require.NoError(t, os.Symlink("does-not-exist", filepath.Join(srcDir, "broken")))

	contents, _, err := gatherCacheContents(srcDir, []string{"."})
	require.NoError(t, err)

	t.Run("PreservedAsSymlinkEntries", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "preserve.tgz")
		f, gz, tarWriter, err := tarGzWriter(target, false)
		require.NoError(t, err)
		_, err = buildArchive(ctx, buildArchiveOptions{
			tarWriter:        tarWriter,
			rootPath:         srcDir,
			paths:            contents,
			logger:           logger,
			preserveSymlinks: true,
		})
		require.NoError(t, err)
		require.NoError(t, tarWriter.Close())
		require.NoError(t, gz.Close())
		require.NoError(t, f.Close())

		headers := collectTarHeaders(t, target)

		require.Contains(t, headers, "link.txt")
		assert.Equal(t, byte(tar.TypeSymlink), headers["link.txt"].Typeflag)
		assert.Equal(t, "real.txt", headers["link.txt"].Linkname)

		require.Contains(t, headers, "dirlink")
		assert.Equal(t, byte(tar.TypeSymlink), headers["dirlink"].Typeflag)
		assert.Equal(t, "subdir", headers["dirlink"].Linkname)

		// A broken symlink is preserved verbatim, not dropped.
		require.Contains(t, headers, "broken")
		assert.Equal(t, byte(tar.TypeSymlink), headers["broken"].Typeflag)
		assert.Equal(t, "does-not-exist", headers["broken"].Linkname)

		require.Contains(t, headers, "real.txt")
		assert.Equal(t, byte(tar.TypeReg), headers["real.txt"].Typeflag)
	})

	t.Run("DereferencedWhenDisabled", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "deref.tgz")
		f, gz, tarWriter, err := tarGzWriter(target, false)
		require.NoError(t, err)
		_, err = buildArchive(ctx, buildArchiveOptions{
			tarWriter: tarWriter,
			rootPath:  srcDir,
			paths:     contents,
			logger:    logger,
		})
		require.NoError(t, err)
		require.NoError(t, tarWriter.Close())
		require.NoError(t, gz.Close())
		require.NoError(t, f.Close())

		headers := collectTarHeaders(t, target)

		// The symlink to a regular file is stored as a regular file with the
		// target's contents; the broken symlink is dropped entirely.
		require.Contains(t, headers, "link.txt")
		assert.Equal(t, byte(tar.TypeReg), headers["link.txt"].Typeflag)
		assert.NotContains(t, headers, "broken")
	})
}

func TestValidateRelativePath(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "tmp", "root")
	for _, tc := range []struct {
		name     string
		filePath string
		valid    bool
	}{
		{name: "NameWithDotsAllowed", filePath: "something..1.0.tgz", valid: true},
		{name: "NameStartingWithDotsAllowed", filePath: "..data", valid: true},
		{name: "NestedNameWithDotsAllowed", filePath: filepath.Join("sub", "foo..bar"), valid: true},
		{name: "DottedDirectoryNameAllowed", filePath: filepath.Join("my..dir", "file.txt"), valid: true},
		{name: "DirectoryNameStartingWithDotsAllowed", filePath: filepath.Join("..my_dir", "file.txt"), valid: true},
		{name: "TraversalRejected", filePath: filepath.Join("..", "escape"), valid: false},
		{name: "ParentRejected", filePath: "..", valid: false},
		{name: "NestedTraversalRejected", filePath: filepath.Join("a", "..", "..", "b"), valid: false},
		{name: "AbsolutePathRejected", filePath: func() string {
			if runtime.GOOS == "windows" {
				return `C:\absolute\file`
			}
			return filepath.Join(root, "file")
		}(), valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRelativePath(tc.filePath, root)
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestValidateSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink preservation is not supported on Windows")
	}
	root := filepath.Join(string(filepath.Separator), "tmp", "root")
	for _, tc := range []struct {
		name     string
		linkname string
		linkPath string
		valid    bool
	}{
		{name: "TargetInSameDirectoryAllowed", linkname: "real.txt", linkPath: filepath.Join(root, "link.txt"), valid: true},
		{name: "TargetOfDotAllowed", linkname: ".", linkPath: filepath.Join(root, "link"), valid: true},
		{name: "TargetTraversingWithinRootAllowed", linkname: "a/../b", linkPath: filepath.Join(root, "link"), valid: true},
		{name: "TargetClimbingToRootFromSubdirAllowed", linkname: "../real.txt", linkPath: filepath.Join(root, "sub", "link"), valid: true},
		// A name that merely starts with dots is not a traversal.
		{name: "TargetNameStartingWithDotsAllowed", linkname: "..data", linkPath: filepath.Join(root, "link"), valid: true},
		{name: "TargetOfParentRejected", linkname: "..", linkPath: filepath.Join(root, "link"), valid: false},
		{name: "TargetEscapingRootRejected", linkname: "../../escape", linkPath: filepath.Join(root, "sub", "link"), valid: false},
		{name: "AbsoluteTargetRejected", linkname: "/etc/passwd", linkPath: filepath.Join(root, "link"), valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSymlinkTarget(tc.linkname, tc.linkPath, root)
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestExtractTarballPreserveSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink preservation is not supported on Windows")
	}
	logger := logging.NewGrip("test.archive")
	ctx := t.Context()

	// buildArchiveTo writes the given source dir to a gzipped tarball, preserving
	// symlinks, and returns its path.
	buildArchiveTo := func(t *testing.T, srcDir string) string {
		contents, _, err := gatherCacheContents(srcDir, []string{"."})
		require.NoError(t, err)
		target := filepath.Join(t.TempDir(), "archive.tgz")
		f, gz, tarWriter, err := tarGzWriter(target, false)
		require.NoError(t, err)
		_, err = buildArchive(ctx, buildArchiveOptions{
			tarWriter:        tarWriter,
			rootPath:         srcDir,
			paths:            contents,
			logger:           logger,
			preserveSymlinks: true,
		})
		require.NoError(t, err)
		require.NoError(t, tarWriter.Close())
		require.NoError(t, gz.Close())
		require.NoError(t, f.Close())
		return target
	}

	t.Run("RelativeSymlinkRoundTrips", func(t *testing.T) {
		// Mirror an NPM-style layout: a binary under a nested dir and a relative
		// symlink to it from a sibling .bin directory.
		srcDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "typescript", "bin"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "typescript", "bin", "tsc"), []byte("#!/bin/sh\n"), 0755))
		require.NoError(t, os.MkdirAll(filepath.Join(srcDir, ".bin"), 0755))
		require.NoError(t, os.Symlink(filepath.Join("..", "typescript", "bin", "tsc"), filepath.Join(srcDir, ".bin", "tsc")))

		archive := buildArchiveTo(t, srcDir)
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		destDir := t.TempDir()
		_, err = extractTarball(ctx, f, destDir, nil, true)
		require.NoError(t, err)

		link := filepath.Join(destDir, ".bin", "tsc")
		target, err := os.Readlink(link)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join("..", "typescript", "bin", "tsc"), target)
		// The link resolves to the real file inside the extracted tree.
		contents, err := os.ReadFile(link)
		require.NoError(t, err)
		assert.Equal(t, "#!/bin/sh\n", string(contents))
	})

	t.Run("ExistingSymlinkIsOverwritten", func(t *testing.T) {
		srcDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("payload"), 0644))
		require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")))

		archive := buildArchiveTo(t, srcDir)
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		destDir := t.TempDir()
		_, err = extractTarball(ctx, f, destDir, nil, true)
		require.NoError(t, err)

		// A second extraction into the already-populated tree must overwrite
		// the existing symlink rather than fail with EEXIST.
		_, err = f.Seek(0, io.SeekStart)
		require.NoError(t, err)
		_, err = extractTarball(ctx, f, destDir, nil, true)
		require.NoError(t, err)

		target, err := os.Readlink(filepath.Join(destDir, "link.txt"))
		require.NoError(t, err)
		assert.Equal(t, "real.txt", target)
	})

	t.Run("ExistingRegularFileIsOverwritten", func(t *testing.T) {
		srcDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("payload"), 0644))
		require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")))

		archive := buildArchiveTo(t, srcDir)
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		destDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(destDir, "link.txt"), []byte("stale"), 0644))
		_, err = extractTarball(ctx, f, destDir, nil, true)
		require.NoError(t, err)

		target, err := os.Readlink(filepath.Join(destDir, "link.txt"))
		require.NoError(t, err)
		assert.Equal(t, "real.txt", target)
	})

	t.Run("UnusableSymlinkTargetsAreSkipped", func(t *testing.T) {
		// Absolute or escaping targets (e.g. bazel's convenience symlinks) can
		// never resolve in the restored tree, so extraction skips the entry.
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "outside.txt")
		require.NoError(t, os.WriteFile(outsideFile, []byte("outside"), 0644))

		srcDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("payload"), 0644))
		require.NoError(t, os.Symlink(outsideFile, filepath.Join(srcDir, "absolute-link")))
		require.NoError(t, os.Symlink(filepath.Join("..", "outside.txt"), filepath.Join(srcDir, "escaping-link")))
		require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "valid-link")))

		archive := buildArchiveTo(t, srcDir)
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		destDir := t.TempDir()
		skipped, err := extractTarball(ctx, f, destDir, nil, true)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"absolute-link", "escaping-link"}, skipped)

		contents, err := os.ReadFile(filepath.Join(destDir, "real.txt"))
		require.NoError(t, err)
		assert.Equal(t, "payload", string(contents))
		target, err := os.Readlink(filepath.Join(destDir, "valid-link"))
		require.NoError(t, err)
		assert.Equal(t, "real.txt", target)
		for _, skipped := range []string{"absolute-link", "escaping-link"} {
			_, err := os.Lstat(filepath.Join(destDir, skipped))
			assert.True(t, os.IsNotExist(err), "expected '%s' to not be created", skipped)
		}
	})

	t.Run("ExistingNonEmptyDirectoryFailsExtraction", func(t *testing.T) {
		// The remove before recreating a symlink is deliberately non-recursive:
		// extraction must not silently delete a directory tree to make room.
		srcDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("payload"), 0644))
		require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")))

		archive := buildArchiveTo(t, srcDir)
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		destDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(destDir, "link.txt"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(destDir, "link.txt", "keep.txt"), []byte("keep"), 0644))

		_, err = extractTarball(ctx, f, destDir, nil, true)
		require.Error(t, err)

		kept, err := os.ReadFile(filepath.Join(destDir, "link.txt", "keep.txt"))
		require.NoError(t, err)
		assert.Equal(t, "keep", string(kept))
	})
}

func TestBuildArchiveRoundTrip(t *testing.T) {
	Convey("After building archive with include/exclude filters", t, func() {
		testDir := getDirectoryOfFile()
		logger := logging.NewGrip("test.archive")

		for testCase, makeTarGzWriter := range map[string]func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error){
			"Gzip": func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error) {
				return tarGzWriter(outputFile, false)
			},
			"ParallelGzip": func(outputFile string) (f io.WriteCloser, gz io.WriteCloser, tarWriter *tar.Writer, err error) {
				return tarGzWriter(outputFile, true)
			},
		} {
			Convey(fmt.Sprintf("with %s implementation", testCase), func() {
				outputFile, err := os.CreateTemp("", "artifacts_test_out.tar.gz")
				require.NoError(t, err)
				require.NoError(t, outputFile.Close())
				defer func() {
					assert.NoError(t, os.RemoveAll(outputFile.Name()))
				}()

				f, gz, tarWriter, err := makeTarGzWriter(outputFile.Name())
				require.NoError(t, err)
				includes := []string{"dir1/**"}
				excludes := []string{"*.pdb"}
				var found int
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rootPath := filepath.Join(testDir, "testdata", "archive", "artifacts_in")
				pathsToAdd, _, err := findArchiveContents(ctx, rootPath, includes, []string{})
				require.NoError(t, err)
				found, err = buildArchive(ctx, buildArchiveOptions{
					tarWriter: tarWriter,
					rootPath:  rootPath,
					paths:     pathsToAdd,
					excludes:  excludes,
					logger:    logger,
				})
				So(err, ShouldBeNil)
				So(found, ShouldEqual, 4)
				So(tarWriter.Close(), ShouldBeNil)
				So(gz.Close(), ShouldBeNil)
				So(f.Close(), ShouldBeNil)

				outputDir := t.TempDir()
				f2, gz2, tarReader, err := tarGzReader(outputFile.Name())
				require.NoError(t, err)
				_, err = extractTarballArchive(context.Background(), tarReader, outputDir, []string{}, false)
				defer f2.Close()
				defer gz2.Close()
				So(err, ShouldBeNil)
				exists := utility.FileExists(outputDir)
				So(exists, ShouldBeTrue)
				exists = utility.FileExists(filepath.Join(outputDir, "dir1", "dir2", "test.pdb"))
				So(exists, ShouldBeFalse)

				// Dereference symlinks
				exists = utility.FileExists(filepath.Join(outputDir, "dir1", "dir2", "my_symlink.txt"))
				So(exists, ShouldBeTrue)
				contents, err := os.ReadFile(filepath.Join(outputDir, "dir1", "dir2", "my_symlink.txt"))
				So(err, ShouldBeNil)
				So(strings.Trim(string(contents), "\r\n\t "), ShouldEqual, "Hello, World")
			})
		}
	})
}

func TestFindArchiveContentsSymLink(t *testing.T) {
	testDir := getDirectoryOfFile()
	root := filepath.Join(testDir, "testdata", "archive", "symlink")

	// create a invalid.txt symlink that points outside of the root
	invalidLinkPath := filepath.Join(root, "invalid.txt")
	require.NoError(t, os.Symlink("/etc/passwd", invalidLinkPath))
	t.Cleanup(func() {
		require.NoError(t, os.Remove(invalidLinkPath))
	})

	t.Run("SymLinksStayUnresolved", func(t *testing.T) {
		files, size, err := findArchiveContents(t.Context(), root, []string{"*.txt"}, []string{})
		require.NoError(t, err)
		require.Len(t, files, 2)
		assert.Equal(t, "invalid.txt", filepath.Base(files[0].path))
		assert.Equal(t, "valid.txt", filepath.Base(files[1].path))
		assert.Equal(t, 5, size)
	})
}

func TestGlobPatternBehavior(t *testing.T) {
	testDir := getDirectoryOfFile()

	// dir1/dir2/my_symlink.txt
	// dir1/dir2/test.pdb
	// dir1/dir2/testfile.txt

	rootPath := filepath.Join(testDir, "testdata", "archive", "artifacts_in")

	// Test directory glob patterns with different behaviors
	testCases := map[string][]string{
		"dir1":    {"dir1"},                                                                                          // directory itself
		"dir1/":   {},                                                                                                // nothing (trailing slash)
		"dir1/*":  {"dir1/dir2"},                                                                                     // direct children only
		"dir1/**": {"dir1", "dir1/dir2", "dir1/dir2/my_symlink.txt", "dir1/dir2/test.pdb", "dir1/dir2/testfile.txt"}, // everything recursively
	}

	for pattern, expectedPaths := range testCases {
		t.Run(pattern, func(t *testing.T) {
			files, _, err := findArchiveContents(t.Context(), rootPath, []string{pattern}, []string{})
			require.NoError(t, err)
			assert.Equal(t, len(expectedPaths), len(files), "pattern '%s' should find %d files", pattern, len(expectedPaths))

			var actualPaths []string
			for _, f := range files {
				rel, err := filepath.Rel(rootPath, f.path)
				require.NoError(t, err)
				actualPaths = append(actualPaths, filepath.ToSlash(rel))
			}
			assert.ElementsMatch(t, expectedPaths, actualPaths, "pattern '%s' should find expected paths", pattern)
		})
	}
}

func TestGlobPatternCombinations(t *testing.T) {
	testDir := getDirectoryOfFile()
	rootPath := filepath.Join(testDir, "testdata", "glob_combinations")

	// Test cases with combinations of include and exclude patterns
	testCases := []struct {
		name          string
		includes      []string
		excludes      []string
		expectedPaths []string
	}{
		{
			// Should recursively find all java files in the fixture folder
			name:     "AllJavaFiles",
			includes: []string{"./**.java"},
			excludes: []string{},
			expectedPaths: []string{
				"src/main.java",
				"src/util.java",
				"src/subdir/helper.java",
				"src/subdir/test.java",
			},
		},
		{
			// Should recursively find all json and md files in the fixture folder
			name:     "MultipleIncludes",
			includes: []string{"**.json", "**.md"},
			excludes: []string{},
			expectedPaths: []string{
				"config/local.json",
				"config/settings.json",
				"docs/guide.md",
			},
		},
		{
			// Should recursively find all files in the config directory, and include the directory itself
			name:     "SpecificDirectory",
			includes: []string{"config/**"},
			expectedPaths: []string{
				"config",
				"config/local.json",
				"config/settings.json",
			},
		},
		{
			// Should include every folder and file one level under src, but not recursively.
			name:     "DirectChildrenOnly",
			includes: []string{"src/*"},
			excludes: []string{},
			expectedPaths: []string{
				"src/main.java",
				"src/subdir",
				"src/util.java",
			},
		},
		{
			// Should include every folder under src recursively, and also just a specific file.
			name:     "SpecificFiles",
			includes: []string{"config/local.json", "src/**"},
			excludes: []string{},
			expectedPaths: []string{
				"config/local.json",
				"src",
				"src/main.java",
				"src/util.java",
				"src/subdir",
				"src/subdir/helper.java",
				"src/subdir/test.java",
			},
		},
		{
			// Should include both specified files only.
			name:     "SpecificFilesAndWildcard",
			includes: []string{"src/main.java", "src/util.java"},
			excludes: []string{},
			expectedPaths: []string{
				"src/main.java",
				"src/util.java",
			},
		},
		{
			// Tracking the legacy behavior, wildcards before the last slash don't return results due to how prefixes are matched.
			// This test exercises the code for "**" wildcard final path element.
			name:          "WildcardsBeforeEndDontWork",
			includes:      []string{"*/**"},
			excludes:      []string{},
			expectedPaths: []string{},
		},
		{
			// Tracking the legacy behavior, wildcards before the last slash don't return results due to how prefixes are matched.
			// This test exercises the code path without a "**" wildcard final path element.
			name:          "WildcardsBeforeEndDontWorkWithSpecificEnding",
			includes:      []string{"*/main.java"},
			excludes:      []string{},
			expectedPaths: []string{},
		},
		{
			// Tracking the legacy behavior, wildcards before the last slash don't return results due to how prefixes are matched.
			// This test exercises the code path with a "**.java" wildcard final path element, which is distinct from bare '**'.
			name:          "WildcardsBeforeEndDontWorkWithDoubleWildcardEnding",
			includes:      []string{"*/**.java"},
			excludes:      []string{},
			expectedPaths: []string{},
		},
		{
			// Tracking the legacy behavior, wildcards before the last slash don't return results due to how prefixes are matched.
			// This test exercises the code path with no double wildcard but a wildcard in the final path element.
			name:          "WildcardsBeforeEndDontWorkWithSingleWildcardEnding",
			includes:      []string{"*/*.java"},
			excludes:      []string{},
			expectedPaths: []string{},
		},
		{
			// This tracks the legacy behavior that never returns anything if the include pattern ends in a slash.
			name:          "EndingInSlashReturnsNone",
			includes:      []string{"src/"},
			excludes:      []string{},
			expectedPaths: []string{},
		},
		{
			// Tests using infrequently used "?" wildcard, which matches a single character.
			// This particular one should match a single file.
			name:     "TestQuestionMarkWildcard",
			includes: []string{"config/loc??.json"},
			excludes: []string{},
			expectedPaths: []string{
				"config/local.json",
			},
		},
		//
		// Test Exclusions. Note that we have to include the rootPath because the util function
		// currently requires the exclude math to match the full joined path, not just the suffix
		// to the root path provided.
		//
		{
			// The '*.java' doesn't actually exclude anything because filepath.Match is used on the whole path
			// This is preserving legacy behavior.
			name:     "FailToExcludeEverythingSingleStar",
			includes: []string{"**.java"},
			excludes: []string{"*.java"},
			expectedPaths: []string{
				"src/main.java",
				"src/util.java",
				"src/subdir/helper.java",
				"src/subdir/test.java",
			},
		},
		{
			// The '**' doesn't actually exclude anything because filepath.Match doesn't handle double wildcards.
			name:     "FailToExcludeEverythingDoubleStar",
			includes: []string{"**.java"},
			excludes: []string{"**"},
			expectedPaths: []string{
				"src/main.java",
				"src/util.java",
				"src/subdir/helper.java",
				"src/subdir/test.java",
			},
		},
		{
			// This excludes the only file explicitly included, resulting in no matches.
			name:          "SpecificFileAndExclude",
			includes:      []string{"src/main.java"},
			excludes:      []string{filepath.Join(rootPath, "src/main.java")},
			expectedPaths: []string{},
		},
		{
			// This excludes a wiledcard that matches the file explicitly included, resulting in no matches.
			name:          "SpecificFileAndExcludeWildcard",
			includes:      []string{"src/main.java"},
			excludes:      []string{filepath.Join(rootPath, "src/*.java")},
			expectedPaths: []string{},
		},
		{
			// This excludes one of the java files marked under src, leaving only the remaining one.
			name:     "SingleWildcardAndExcludeSpecific",
			includes: []string{"src/*.java"},
			excludes: []string{filepath.Join(rootPath, "src/main.java")},
			expectedPaths: []string{
				"src/util.java",
			},
		},
		{
			// This excludes one of the java files marked under src, leaving the remaining ones obtained recursively
			name:     "DoubleWildcardAndExcludeSpecific",
			includes: []string{"src/**.java"},
			excludes: []string{filepath.Join(rootPath, "src/main.java")},
			expectedPaths: []string{
				"src/subdir/helper.java",
				"src/subdir/test.java",
				"src/util.java",
			},
		},
		{
			// This excludes all the direct subfiles of src, leaving only the deeper recursive files.
			name:     "DoubleWildcardAndExcludeWildcard",
			includes: []string{"src/**.java"},
			excludes: []string{filepath.Join(rootPath, "src/*.java")},
			expectedPaths: []string{
				"src/subdir/helper.java",
				"src/subdir/test.java",
			},
		},
		{
			// Combines the exclusion of direct subfiles of src, and one specific subdirectory file.
			name:     "DoubleWildcardAndExcludeWildcardAndSpecificFile",
			includes: []string{"src/**.java"},
			excludes: []string{filepath.Join(rootPath, "src/*.java"), filepath.Join(rootPath, "src/subdir/test.java")},
			expectedPaths: []string{
				"src/subdir/helper.java",
			},
		},
		{
			// Combines the exclusion of direct subfiles of src, and one specific subdirectory file, but uses "**"
			// which includes returning the directories themselves as well.
			name:     "DoubleWildcardAllAndExcludeWildcardAndSpecificFile",
			includes: []string{"src/**"},
			excludes: []string{filepath.Join(rootPath, "src/*.java"), filepath.Join(rootPath, "src/subdir/test.java")},
			expectedPaths: []string{
				"src",
				"src/subdir",
				"src/subdir/helper.java",
			},
		},
		{
			// Tests that excluding a directory using a trailing slash works, despite
			// this not working for includes. This preserves legacy behavior.
			name:     "ExcludeDirectoriesFromDoubleWildcard",
			includes: []string{"config/**"},
			excludes: []string{filepath.Join(rootPath, "config/")},
			expectedPaths: []string{
				"config/local.json",
				"config/settings.json",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files, _, err := findArchiveContents(t.Context(), rootPath, tc.includes, tc.excludes)
			require.NoError(t, err)

			var actualPaths []string
			for _, f := range files {
				rel, err := filepath.Rel(rootPath, f.path)
				require.NoError(t, err)
				actualPaths = append(actualPaths, filepath.ToSlash(rel))
			}

			assert.ElementsMatch(t, tc.expectedPaths, actualPaths,
				"includes: %v, excludes: %v should find expected paths", tc.includes, tc.excludes)
		})
	}
}
