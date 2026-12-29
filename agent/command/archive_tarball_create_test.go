package command

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/jasper"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestTarGzPackParseParams(t *testing.T) {
	Convey("With a targz pack command", t, func() {
		var cmd *tarballCreate

		Convey("when parsing params into the command", func() {

			cmd = &tarballCreate{}

			Convey("a missing target should cause an error", func() {

				params := map[string]any{
					"source_dir": "s",
					"include":    []string{"i"},
				}
				So(cmd.ParseParams(params), ShouldNotBeNil)

			})

			Convey("a missing source_dir should cause an error", func() {

				params := map[string]any{
					"target":  "t",
					"include": []string{"i"},
				}
				So(cmd.ParseParams(params), ShouldNotBeNil)

			})

			Convey("an empty include field should cause an error", func() {

				params := map[string]any{
					"target":     "t",
					"source_dir": "s",
				}
				So(cmd.ParseParams(params), ShouldNotBeNil)

			})

			Convey("a valid set of params should be parsed into the"+
				" corresponding fields of the targz pack command", func() {

				params := map[string]any{
					"target":        "t",
					"source_dir":    "s",
					"include":       []string{"i", "j"},
					"exclude_files": []string{"e", "f"},
				}
				So(cmd.ParseParams(params), ShouldBeNil)

				So(cmd.Target, ShouldEqual, params["target"])
				So(cmd.SourceDir, ShouldEqual, params["source_dir"])
				So(cmd.Include, ShouldResemble, params["include"])
				So(cmd.ExcludeFiles, ShouldResemble, params["exclude_files"])

			})

			Convey("verbose should default to false when not set", func() {
				params := map[string]any{
					"target":     "t",
					"source_dir": "s",
					"include":    []string{"i"},
				}
				So(cmd.ParseParams(params), ShouldBeNil)
				So(cmd.Verbose, ShouldBeFalse)
			})

			Convey("verbose should be true when set to true", func() {
				params := map[string]any{
					"target":     "t",
					"source_dir": "s",
					"include":    []string{"i"},
					"verbose":    true,
				}
				So(cmd.ParseParams(params), ShouldBeNil)
				So(cmd.Verbose, ShouldBeTrue)
			})

		})
	})
}

func TestTarGzCommandMakeArchive(t *testing.T) {
	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{Task: task.Task{Id: "task"}, Project: model.Project{}}
	logger, _ := comm.GetLoggerProducer(t.Context(), &conf.Task, nil)

	Convey("With a targz pack command", t, func() {
		testDataDir := filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "archive")
		var cmd *tarballCreate

		Convey("when building an archive", func() {

			cmd = &tarballCreate{}

			Convey("the correct files should be included and excluded", func() {

				target, err := os.CreateTemp("", "target.tgz")
				require.NoError(t, err)
				defer func() {
					assert.NoError(t, os.RemoveAll(target.Name()))
				}()
				require.NoError(t, target.Close())
				outputDir := t.TempDir()

				params := map[string]any{
					"target":        target.Name(),
					"source_dir":    testDataDir,
					"include":       []string{"targz_me/dir1/**"},
					"exclude_files": []string{"*.pdb"},
				}

				So(cmd.ParseParams(params), ShouldBeNil)
				So(cmd.Target, ShouldEqual, target.Name())
				So(cmd.SourceDir, ShouldEqual, testDataDir)
				So(cmd.Include, ShouldResemble, []string{"targz_me/dir1/**"})
				So(cmd.ExcludeFiles, ShouldResemble, []string{"*.pdb"})
				numFound, err := cmd.makeArchive(t.Context(), logger.Task(), false)
				So(err, ShouldBeNil)
				So(numFound, ShouldEqual, 3)

				exists := utility.FileExists(target.Name())
				So(exists, ShouldBeTrue)

				var targetPath string
				if runtime.GOOS == "windows" {
					// On Windows, the tar command is provided by Cygwin, which
					// requires that you pass Unix-style Cygwin paths to it.
					cygpath, err := exec.LookPath("cygpath")
					require.NoError(t, err)

					output := util.NewMBCappedWriter()

					require.NoError(t, jasper.NewCommand().Add([]string{cygpath, "-u", target.Name()}).SetCombinedWriter(output).Run(t.Context()))
					targetPath = strings.TrimSpace(output.String())
				} else {
					targetPath = target.Name()
				}

				So(os.MkdirAll(outputDir, 0755), ShouldBeNil)
				// untar the file
				untarCmd := jasper.BuildCommand("extract test", level.Info, []string{"tar", "-zxvf", targetPath}, outputDir, nil)
				So(untarCmd.Run(context.TODO()), ShouldBeNil)

				// make sure that the correct files were included
				exists = utility.FileExists(filepath.Join(outputDir, "targz_me/dir1/dir2/testfile.txt"))
				So(exists, ShouldBeTrue)

				exists = utility.FileExists(filepath.Join(outputDir, "targz_me/dir1/dir2/test.pdb"))
				So(exists, ShouldBeFalse)
			})

			Convey("empty directories should be included", func() {
				sourceDir := t.TempDir()
				nestedDir := filepath.Join(sourceDir, "dir1", "dir2")
				require.NoError(t, os.MkdirAll(nestedDir, 0755))

				target, err := os.CreateTemp("", "empty-dirs-*.tgz")
				require.NoError(t, err)
				defer func() {
					assert.NoError(t, os.RemoveAll(target.Name()))
				}()
				require.NoError(t, target.Close())

				params := map[string]any{
					"target":     target.Name(),
					"source_dir": sourceDir,
					"include":    []string{"**"},
				}

				So(cmd.ParseParams(params), ShouldBeNil)
				numFound, err := cmd.makeArchive(t.Context(), logger.Task(), false)
				So(err, ShouldBeNil)
				So(numFound, ShouldEqual, 2)

				info, err := os.Stat(target.Name())
				So(err, ShouldBeNil)
				So(info.Size(), ShouldBeGreaterThan, int64(0))

				outputDir := t.TempDir()
				f, gz, tarReader, err := tarGzReader(target.Name())
				require.NoError(t, err)
				defer f.Close()
				defer gz.Close()

				_, extractErr := extractTarballArchive(t.Context(), tarReader, outputDir, []string{}, false)
				So(extractErr, ShouldBeNil)
				assert.DirExists(t, filepath.Join(outputDir, "dir1"))
				assert.DirExists(t, filepath.Join(outputDir, "dir1", "dir2"))
			})

			Convey("directory mode values should be valid (not include type bits)", func() {
				sourceDir := t.TempDir()
				nestedDir := filepath.Join(sourceDir, "lib")
				require.NoError(t, os.MkdirAll(nestedDir, 0755))

				target, err := os.CreateTemp("", "mode-test-*.tgz")
				require.NoError(t, err)
				defer func() {
					assert.NoError(t, os.RemoveAll(target.Name()))
				}()
				require.NoError(t, target.Close())

				params := map[string]any{
					"target":     target.Name(),
					"source_dir": sourceDir,
					"include":    []string{"**"},
				}

				So(cmd.ParseParams(params), ShouldBeNil)
				numFound, err := cmd.makeArchive(t.Context(), logger.Task(), false)
				So(err, ShouldBeNil)
				So(numFound, ShouldEqual, 1)

				// Read the tarball and verify mode values are reasonable
				f, gz, tarReader, err := tarGzReader(target.Name())
				require.NoError(t, err)
				defer f.Close()
				defer gz.Close()

				for {
					hdr, err := tarReader.Next()
					if err == io.EOF {
						break
					}
					require.NoError(t, err)

					// Mode should only contain permission bits (max 0777), not type bits
					// Type bits like os.ModeDir (1 << 31) would make the value much larger
					// Python's tarfile module fails with OverflowError if mode > C int max
					mode := hdr.Mode
					So(mode, ShouldBeLessThanOrEqualTo, int64(07777)) // Max valid mode is 07777
					So(mode, ShouldBeGreaterThanOrEqualTo, int64(0))

					if hdr.Typeflag == tar.TypeDir {
						// Directory modes should be reasonable (typically 0755 or similar)
						// Verify it doesn't have high bits set that would cause Python overflow
						So(mode, ShouldBeLessThan, int64(010000)) // Should be < 010000 (no high bits)
					}
				}
			})
		})
	})
}

func TestTarballCreateSetsWorkdirBoundaryAttributeOnViolation(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, tp.Shutdown(ctx))
	})

	ctx, span := tp.Tracer("test").Start(t.Context(), "test")

	comm := client.NewMock("http://localhost.com")
	testDir := t.TempDir()
	workDir := filepath.Join(testDir, "workdir")
	sourceDir := filepath.Join(testDir, "source")
	target := filepath.Join(testDir, "outside-workdir.tgz")
	require.NoError(t, os.Mkdir(workDir, 0755))
	require.NoError(t, os.Mkdir(sourceDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "input.txt"), []byte("archive contents"), 0600))

	conf := &internal.TaskConfig{
		WorkDir:    workDir,
		Expansions: util.Expansions{},
		Task:       task.Task{},
		Project:    model.Project{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	cmd := tarballCreateFactory().(*tarballCreate)
	cmd.Target = target
	cmd.SourceDir = sourceDir
	cmd.Include = []string{"input.txt"}

	require.NoError(t, cmd.Execute(ctx, comm, logger, conf))
	require.FileExists(t, target)
	span.End()

	ended := spanRecorder.Ended()
	require.Len(t, ended, 1)

	found := false
	for _, attr := range ended[0].Attributes() {
		if string(attr.Key) == workdirBoundaryViolationAttribute {
			assert.True(t, attr.Value.AsBool(), "workdir boundary violation attribute should be true")
			found = true
		}
	}
	assert.True(t, found, "workdir boundary violation attribute was not set on the span")
}
