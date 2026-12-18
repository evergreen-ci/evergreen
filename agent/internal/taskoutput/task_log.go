package taskoutput

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"

	"github.com/evergreen-ci/evergreen/agent/internal/redactor"
	"github.com/evergreen-ci/evergreen/model/s3usage"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

// UploadTaskLogFileForOutput uploads the file at path as the given task's task
// log, using the provided task log output rather than resolving it from the
// task. This is meant to write a task log on behalf of a task that has not run
// (e.g. a virtual task).
func UploadTaskLogFileForOutput(ctx context.Context, tsk task.Task, output task.TaskLogOutput, path string, redactionOpts redactor.RedactionOptions, s3Usage *s3usage.S3Usage) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.Wrapf(err, "opening task log file '%s'", path)
	}
	defer f.Close()

	sender, err := task.NewTaskLogSenderForOutput(ctx, tsk, output, task.EvergreenSenderOptions{S3Usage: s3Usage}, task.TaskLogTypeTask)
	if err != nil {
		return errors.Wrapf(err, "creating task log sender for task '%s'", tsk.Id)
	}
	sender = redactor.NewRedactingSender(sender, redactionOpts)

	catcher := grip.NewBasicCatcher()
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadString('\n')
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			sender.Send(ctx, message.ConvertToComposer(level.Info, line))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			catcher.Wrapf(err, "reading task log file '%s'", path)
			break
		}
	}
	catcher.Wrapf(sender.Close(), "closing task log sender for task '%s'", tsk.Id)

	return catcher.Resolve()
}
