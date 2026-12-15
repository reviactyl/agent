package server

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"

	"github.com/reviactyl/agent/environment"
	"github.com/reviactyl/agent/internal/ufs"
	"github.com/reviactyl/agent/remote"
	"github.com/reviactyl/agent/server/backup"
	"github.com/reviactyl/agent/server/filesystem"
)

// Notifies the panel of a backup's state and returns an error if one is encountered
// while performing this action.
func (s *Server) notifyPanelOfBackup(uuid string, ad *backup.ArchiveDetails, successful bool) error {
	if err := s.client.SetBackupStatus(s.Context(), uuid, ad.ToRequest(successful)); err != nil {
		if !remote.IsRequestError(err) {
			s.Log().WithFields(log.Fields{
				"backup": uuid,
				"error":  err,
			}).Error("failed to notify panel of backup status due to agent error")
			return err
		}

		return errors.New(err.Error())
	}

	return nil
}

// Get all of the ignored files for a server based on its root ignore files.
func (s *Server) getServerwideIgnoredFiles() (string, error) {
	var combined bytes.Buffer
	for _, name := range []string{".pteroignore", ".ignore"} {
		// These are trusted backup metadata, not files being exposed to a user.
		// Open through UnixFS to retain root containment while bypassing the
		// user-facing denylist enforced by Filesystem.File.
		f, err := s.Filesystem().UnixFS().Open(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return "", err
		}
		if st.Mode()&os.ModeSymlink != 0 || st.Size() > filesystem.MaxIgnoreLength {
			// Ignore symlinked files and files larger than the supported limit.
			_ = f.Close()
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(f, filesystem.MaxIgnoreLength+1))
		closeErr := f.Close()
		if readErr != nil {
			return "", readErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if len(b) > filesystem.MaxIgnoreLength {
			continue
		}
		if combined.Len() > 0 && len(b) > 0 && combined.Bytes()[combined.Len()-1] != '\n' {
			combined.WriteByte('\n')
		}
		combined.Write(b)
	}
	if err := filesystem.ValidateIgnore(combined.String()); err != nil {
		return "", errors.WrapIf(err, "backup: invalid ignore file")
	}
	return combined.String(), nil
}

// Backup performs a server backup and then emits the event over the server
// websocket. We let the actual backup system handle notifying the panel of the
// status, but that won't emit a websocket event.
func (s *Server) Backup(b backup.BackupInterface) error {
	ignored := b.Ignored()
	var ad *backup.ArchiveDetails
	var err error
	if b.Ignored() == "" {
		i, ignoreErr := s.getServerwideIgnoredFiles()
		if ignoreErr != nil {
			log.WithField("server", s.ID()).WithField("error", ignoreErr).Warn("failed to get server-wide ignored files")
			// Do not create an archive without exclusions that could not be
			// loaded or validated.
			err = ignoreErr
		} else {
			ignored = i
		}
	}

	if err == nil {
		ad, err = b.Generate(s.Context(), s.Filesystem(), ignored)
	}
	if err != nil {
		if err := s.notifyPanelOfBackup(b.Identifier(), &backup.ArchiveDetails{}, false); err != nil {
			s.Log().WithFields(log.Fields{
				"backup": b.Identifier(),
				"error":  err,
			}).Warn("failed to notify panel of failed backup state")
		} else {
			s.Log().WithField("backup", b.Identifier()).Info("notified panel of failed backup state")
		}

		s.Events().Publish(BackupCompletedEvent+":"+b.Identifier(), map[string]interface{}{
			"uuid":          b.Identifier(),
			"is_successful": false,
			"checksum":      "",
			"checksum_type": "sha1",
			"file_size":     0,
		})

		return errors.WrapIf(err, "backup: error while generating server backup")
	}

	// Try to notify the panel about the status of this backup. If for some reason this request
	// fails, delete the archive from the daemon and return that error up the chain to the caller.
	if notifyError := s.notifyPanelOfBackup(b.Identifier(), ad, true); notifyError != nil {
		_ = b.Remove()

		s.Events().Publish(BackupCompletedEvent+":"+b.Identifier(), map[string]interface{}{
			"uuid":          b.Identifier(),
			"is_successful": false,
			"checksum":      "",
			"checksum_type": "sha1",
			"file_size":     0,
		})

		s.Log().WithField("error", notifyError).Info("failed to notify panel of successful backup state")
		return notifyError
	} else {
		s.Log().WithField("backup", b.Identifier()).Info("notified panel of successful backup state")
	}

	// Emit an event over the socket so we can update the backup in realtime on
	// the frontend for the server.
	s.Events().Publish(BackupCompletedEvent+":"+b.Identifier(), map[string]interface{}{
		"uuid":          b.Identifier(),
		"is_successful": true,
		"checksum":      ad.Checksum,
		"checksum_type": "sha1",
		"file_size":     ad.Size,
	})

	return nil
}

// RestoreBackup calls the Restore function on the provided backup. Once this
// restoration is completed an event is emitted to the websocket to notify the
// Panel that is has been completed. If truncate is set, all of the server's
// files are deleted once it has stopped, before the backup is restored.
//
// In addition to the websocket event an API call is triggered to notify the
// Panel of the new state.
func (s *Server) RestoreBackup(b backup.BackupInterface, reader io.ReadCloser, truncate bool) (err error) {
	// Local backups will not pass a reader through to this function, so check first
	// to make sure it is a valid reader before trying to close it.
	if reader != nil {
		defer reader.Close()
	}
	// Send an API call to the Panel as soon as this function is done running so that
	// the Panel is informed of the restoration status of this backup.
	defer func() {
		if rerr := s.client.SendRestorationStatus(s.Context(), b.Identifier(), err == nil); rerr != nil {
			s.Log().WithField("error", rerr).WithField("backup", b.Identifier()).Error("failed to notify Panel of backup restoration status")
		}
	}()

	// Don't try to restore the server until we have completely stopped the running
	// instance, otherwise you'll likely hit all types of write errors. The server
	// cannot be started again while it is being restored.
	if s.Environment.State() != environment.ProcessOfflineState {
		if err = s.Environment.WaitForStop(s.Context(), 2*time.Minute, false); err != nil {
			if !cerrdefs.IsNotFound(err) {
				return errors.WrapIf(err, "server/backup: restore: failed to wait for container stop")
			}
		}
	}
	if truncate {
		s.Log().Info("deleting server files before restoring backup")
		if err = s.Filesystem().TruncateRootDirectory(); err != nil {
			return errors.WrapIf(err, "server/backup: restore: failed to delete server files")
		}
	}

	// Attempt to restore the backup to the server by running through each entry
	// in the file one at a time and writing them to the disk.
	s.Log().Debug("starting file writing process for backup restoration")
	type restoredDirectory struct {
		path    string
		mode    fs.FileMode
		modTime time.Time
	}
	var directoryMu sync.Mutex
	var directories []restoredDirectory
	err = b.Restore(s.Context(), reader, func(file string, info fs.FileInfo, linkTarget string, r io.ReadCloser) error {
		defer r.Close()
		s.Events().Publish(DaemonMessageEvent, "(restoring): "+file)
		if info.Mode()&fs.ModeSymlink != 0 {
			if linkTarget == "" {
				target, err := io.ReadAll(io.LimitReader(r, 4097))
				if err != nil || len(target) > 4096 {
					return errors.New("backup: invalid symlink target")
				}
				linkTarget = string(target)
			}
			if len(linkTarget) > 4096 {
				return errors.New("backup: invalid symlink target")
			}
			if err := s.Filesystem().CreateDirectory("", filepath.Dir(file)); err != nil {
				return err
			}
			if existing, err := s.Filesystem().UnixFS().Lstat(file); err == nil {
				if existing.IsDir() {
					return errors.New("backup: cannot replace directory with symlink")
				}
				if err := s.Filesystem().Delete(file); err != nil {
					return err
				}
			} else if !errors.Is(err, ufs.ErrNotExist) {
				return err
			}
			return s.Filesystem().Symlink(linkTarget, file)
		}
		if info.IsDir() {
			if err := s.Filesystem().CreateDirectory("", file); err != nil {
				return err
			}
			directoryMu.Lock()
			// Restore rwx permissions without reintroducing special privilege bits
			// from an archive supplied by the backup source.
			directories = append(directories, restoredDirectory{file, info.Mode().Perm(), info.ModTime()})
			directoryMu.Unlock()
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		// TODO: since this will be called a lot, it may be worth adding an optimized
		// Write with Chtimes method to the UnixFS that is able to re-use the
		// same dirfd and file name.
		if err := s.Filesystem().Write(file, r, info.Size(), info.Mode()); err != nil {
			return err
		}
		if err := s.Filesystem().Chmod(file, info.Mode().Perm()); err != nil {
			return err
		}
		atime := info.ModTime()
		return s.Filesystem().Chtimes(file, atime, atime)
	})
	if err != nil {
		return errors.WithStackIf(err)
	}
	// Apply directory metadata after its children so extraction does not reset the
	// timestamp or fail while writing into a read-only directory.
	sort.Slice(directories, func(i, j int) bool {
		return len(directories[i].path) > len(directories[j].path)
	})
	for _, directory := range directories {
		if err = s.Filesystem().Chtimes(directory.path, directory.modTime, directory.modTime); err != nil {
			return errors.WithStackIf(err)
		}
		if err = s.Filesystem().Chmod(directory.path, directory.mode); err != nil {
			return errors.WithStackIf(err)
		}
	}

	return nil
}
