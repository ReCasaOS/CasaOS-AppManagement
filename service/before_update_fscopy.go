package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// The copy before an update sits under /DATA, which other containers can mount and change at
// any time. What reads or writes it goes through here: a path is opened one name at a time from
// "/", and a link met on the way is an error, never followed. Inside a tree, a link is copied as
// a link.

// copyFileLimit bounds what a saved compose file, .env or manifest may hold when read whole.
const copyFileLimit = 16 << 20

// noLinkStart is where the walk to p starts: the storage root may itself be a link the owner made
// (/DATA onto a disk), so it alone is resolved; nothing below it is followed.
func noLinkStart(p string) string {
	p = filepath.Clean(p)
	root := filepath.Clean(beforeUpdateStorageRoot)
	rest, ok := strings.CutPrefix(p, root+"/")
	if !ok {
		return p
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return p
	}

	return filepath.Join(real, rest)
}

// openDirNoLink opens the folder p without following any link. mode, when not 0, makes the
// folders that are missing, with that mode.
func openDirNoLink(p string, mode uint32) (int, error) {
	p = noLinkStart(p)
	if !filepath.IsAbs(p) {
		return -1, fmt.Errorf("%q is not an absolute path", p)
	}
	fd, err := unix.Open("/", unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, name := range strings.Split(p, "/") {
		if name == "" {
			continue
		}
		if mode != 0 {
			if err := unix.Mkdirat(fd, name, mode); err != nil && !errors.Is(err, unix.EEXIST) {
				unix.Close(fd)
				return -1, fmt.Errorf("%s in %q cannot be made: %w", name, p, err)
			}
		}
		next, err := unix.Openat(fd, name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("%s in %q is not a folder opened without following a link: %w", name, p, err)
		}
		fd = next
	}

	return fd, nil
}

// openFolderAt opens the folder name of dir, never through a link.
func openFolderAt(dir int, name string) (int, error) {
	fd, err := unix.Openat(dir, name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("%s is not a folder opened without following a link: %w", name, err)
	}

	return fd, nil
}

// statNoLink is Lstat of p, its parents opened without following a link.
func statNoLink(p string) (unix.Stat_t, error) {
	var st unix.Stat_t
	dir, err := openDirNoLink(filepath.Dir(p), 0)
	if err != nil {
		return st, err
	}
	defer unix.Close(dir)

	return st, unix.Fstatat(dir, filepath.Base(p), &st, unix.AT_SYMLINK_NOFOLLOW)
}

// procFd names the open fd as a path the kernel resolves to that very inode.
func procFd(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// openRegularAt opens the regular file name of dir to read it. It is first opened as a path only
// and checked to be a regular file: a fifo or a device put there is never opened.
func openRegularAt(dir int, name string) (int, unix.Stat_t, error) {
	var st unix.Stat_t
	p, err := unix.Openat(dir, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, st, fmt.Errorf("%s cannot be opened without following a link: %w", name, err)
	}
	defer unix.Close(p)
	if err := unix.Fstat(p, &st); err != nil {
		return -1, st, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return -1, st, fmt.Errorf("%s is not a file", name)
	}
	fd, err := unix.Open(procFd(p), unix.O_RDONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, st, fmt.Errorf("%s: %w", name, err)
	}

	return fd, st, nil
}

// readFileNoLink reads the regular file p whole, without following a link.
func readFileNoLink(p string) ([]byte, error) {
	dir, err := openDirNoLink(filepath.Dir(p), 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	fd, _, err := openRegularAt(dir, filepath.Base(p))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	text, err := io.ReadAll(io.LimitReader(f, copyFileLimit+1))
	if err == nil && len(text) > copyFileLimit {
		err = fmt.Errorf("%s is larger than a saved file can be", p)
	}

	return text, err
}

// writeFileNoLink writes data as the new file rel under dir (the folders on the way made 0700),
// never through a link and never over a file already there.
func writeFileNoLink(dir, rel string, data []byte) error {
	d, err := openDirNoLink(filepath.Join(dir, filepath.Dir(rel)), 0o700)
	if err != nil {
		return err
	}
	defer unix.Close(d)

	return writeFileAt(d, filepath.Base(rel), data)
}

func writeFileAt(dir int, name string, data []byte) error {
	fd, err := unix.Openat(dir, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("%s cannot be written: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	_, err = f.Write(data)

	return errors.Join(err, f.Close())
}

// removeAllAt removes the entry name of dir and all it holds, without following a link: a link
// is removed itself. Nothing there is not an error.
func removeAllAt(dir int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	flags := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		sub, err := openFolderAt(dir, name)
		if err != nil {
			return err
		}
		err = emptyAt(sub)
		unix.Close(sub)
		if err != nil {
			return err
		}
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(dir, name, flags); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%s: %w", name, err)
	}

	return nil
}

// emptyAt removes everything the open folder dir holds, without following a link.
func emptyAt(dir int) error {
	names, err := folderNames(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := removeAllAt(dir, name); err != nil {
			return err
		}
	}

	return nil
}

func folderNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	defer f.Close()
	// a dup shares the read position: from the start, whoever read it before
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	return f.Readdirnames(-1)
}

// copyTree copies src onto dst keeping owners, modes, times, extended attributes and links,
// sharing blocks when the filesystem can. A folder is copied as its contents into dst (made when
// missing), dst getting the folder's own owner, mode and times; a file is copied as dst itself,
// which must not exist. Neither side is ever reached through a link. A var so tests can make it fail.
var copyTree = func(ctx context.Context, src, dst string) error {
	dp, err := openDirNoLink(filepath.Dir(dst), 0o755)
	if err != nil {
		return err
	}
	defer unix.Close(dp)

	return copyFrom(ctx, src, dp, filepath.Base(dst))
}

// copyTreeInto is copyTree onto a destination already open: a folder src is copied as its
// contents into the folder dir (name ""), a file src as name in dir. dst is the path it stands
// for. A var so tests can act while a put back runs.
var copyTreeInto = func(ctx context.Context, src, dst string, dir int, name string) error {
	return copyFrom(ctx, src, dir, name)
}

func copyFrom(ctx context.Context, src string, dir int, name string) error {
	sp, err := openDirNoLink(filepath.Dir(src), 0)
	if err != nil {
		return err
	}
	defer unix.Close(sp)
	base := filepath.Base(src)
	var st unix.Stat_t
	if err := unix.Fstatat(sp, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	c := &treeCopy{ctx: ctx}
	defer c.tell(src)

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		s, err := openFolderAt(sp, base)
		if err != nil {
			return err
		}
		defer unix.Close(s)
		if name == "" {
			return c.folderInto(s, dir)
		}
		if err := unix.Mkdirat(dir, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("%s: %w", name, err)
		}
		d, err := openFolderAt(dir, name)
		if err != nil {
			return err
		}
		defer unix.Close(d)
		return c.folderInto(s, d)
	case unix.S_IFREG:
		if name == "" {
			return fmt.Errorf("%s is a file, not a folder to copy into one", src)
		}
		return c.file(sp, base, dir, name)
	default:
		return fmt.Errorf("%s is neither a folder nor a file: it is not copied", src)
	}
}

// treeCopy is one copy of a tree: extended attributes a filesystem will not take are told once.
type treeCopy struct {
	ctx     context.Context
	skipped map[unix.Errno]bool
}

func (c *treeCopy) tell(src string) {
	for errno := range c.skipped {
		logger.Info("some extended attributes were not kept in a copy", zap.String("from", src), zap.String("why", errno.Error()))
	}
}

// entry copies the entry sname of the folder sfd as dname in dfd, where nothing is yet.
// Hard links become separate files.
func (c *treeCopy) entry(sfd int, sname string, dfd int, dname string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(sfd, sname, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", sname, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		if err := unix.Mkdirat(dfd, dname, 0o700); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		s, err := openFolderAt(sfd, sname)
		if err != nil {
			return err
		}
		defer unix.Close(s)
		d, err := openFolderAt(dfd, dname)
		if err != nil {
			return err
		}
		defer unix.Close(d)
		return c.folderInto(s, d)
	case unix.S_IFREG:
		return c.file(sfd, sname, dfd, dname)
	case unix.S_IFLNK:
		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(sfd, sname, buf)
		if err != nil {
			return fmt.Errorf("%s: %w", sname, err)
		}
		if err := unix.Symlinkat(string(buf[:n]), dfd, dname); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		if err := unix.Fchownat(dfd, dname, int(st.Uid), int(st.Gid), unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		// shortcut: a link's extended attributes are not kept, none is known to carry any; keep them when one does
		if err := unix.UtimesNanoAt(dfd, dname, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		return nil
	case unix.S_IFIFO, unix.S_IFCHR, unix.S_IFBLK:
		if err := unix.Mknodat(dfd, dname, st.Mode&unix.S_IFMT|0o600, int(st.Rdev)); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		return keepNodeAttrs(dfd, dname, &st)
	default:
		// a socket is made by whoever listens on it
		return nil
	}
}

// keepNodeAttrs gives the fifo or device node name of dir the owner, mode and times of st. It is
// reached as a path only and checked to be that node: never opened, never through a link.
func keepNodeAttrs(dir int, name string, st *unix.Stat_t) error {
	p, err := unix.Openat(dir, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer unix.Close(p)
	var now unix.Stat_t
	if err := unix.Fstat(p, &now); err != nil {
		return err
	}
	if now.Mode&unix.S_IFMT != st.Mode&unix.S_IFMT {
		return fmt.Errorf("%s is no longer the node it was made as", name)
	}
	if err := unix.Fchownat(p, "", int(st.Uid), int(st.Gid), unix.AT_EMPTY_PATH); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := unix.Fchmodat(unix.AT_FDCWD, procFd(p), st.Mode&0o7777, 0); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	return keepTimes(p, st)
}

// folderInto copies the contents of the open folder src into the open folder dst, then gives
// dst the owner, mode, extended attributes and times of src.
func (c *treeCopy) folderInto(src, dst int) error {
	var st unix.Stat_t
	if err := unix.Fstat(src, &st); err != nil {
		return err
	}
	names, err := folderNames(src)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if err := c.entry(src, name, dst, name); err != nil {
			return err
		}
	}

	if err := keepOwnerAndMode(dst, &st); err != nil {
		return err
	}
	if err := c.xattrs(src, dst); err != nil {
		return err
	}
	// last: writing into it moved its times
	return keepTimes(dst, &st)
}

func (c *treeCopy) file(sfd int, sname string, dfd int, dname string) (err error) {
	in, st, err := openRegularAt(sfd, sname)
	if err != nil {
		return err
	}
	defer unix.Close(in)
	out, err := unix.Openat(dfd, dname, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("%s: %w", dname, err)
	}
	defer func() {
		if closeErr := unix.Close(out); err == nil && closeErr != nil {
			err = fmt.Errorf("%s: %w", dname, closeErr)
		}
	}()

	if err := copyData(in, out, st.Size); err != nil {
		return fmt.Errorf("%s: %w", sname, err)
	}
	if err := keepOwnerAndMode(out, &st); err != nil {
		return err
	}
	if err := c.xattrs(in, out); err != nil {
		return err
	}
	return keepTimes(out, &st)
}

// copyData shares the blocks when the filesystem can, else copies in the kernel, else by hand.
func copyData(in, out int, size int64) error {
	if unix.IoctlFileClone(out, in) == nil {
		return nil
	}
	var copied int64
	for {
		n, err := unix.CopyFileRange(in, nil, out, nil, 1<<30, 0)
		if err == nil && n > 0 {
			copied += int64(n)
			continue
		}
		if err == nil && copied >= size {
			return nil
		}
		// 0 before the size: a filesystem that copies nothing this way, the rest goes by hand
		if err != nil && !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
			return err
		}
		break
	}
	// both offsets stand where the kernel stopped: the rest goes by hand
	buf := make([]byte, 1<<20)
	for {
		n, err := unix.Read(in, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		for done := 0; done < n; {
			w, err := unix.Write(out, buf[done:n])
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return err
			}
			done += w
		}
	}
}

func keepOwnerAndMode(fd int, st *unix.Stat_t) error {
	// the owner first: changing it drops the setuid bits
	if err := unix.Fchown(fd, int(st.Uid), int(st.Gid)); err != nil {
		return err
	}

	return unix.Fchmod(fd, st.Mode&0o7777)
}

// keepTimes sets the times of what fd holds, through its own /proc name: that very inode.
func keepTimes(fd int, st *unix.Stat_t) error {
	return unix.UtimesNanoAt(unix.AT_FDCWD, procFd(fd), []unix.Timespec{st.Atim, st.Mtim}, 0)
}

// xattrs copies the extended attributes of src onto dst, as far as dst's filesystem takes them.
func (c *treeCopy) xattrs(src, dst int) error {
	size, err := unix.Flistxattr(src, nil)
	if err != nil || size == 0 {
		return c.skip(err)
	}
	list := make([]byte, size)
	if size, err = unix.Flistxattr(src, list); err != nil {
		return c.skip(err)
	}
	for _, name := range strings.Split(strings.TrimRight(string(list[:size]), "\x00"), "\x00") {
		n, err := unix.Fgetxattr(src, name, nil)
		if err != nil {
			if err = c.skip(err); err != nil {
				return err
			}
			continue
		}
		value := make([]byte, n)
		if n, err = unix.Fgetxattr(src, name, value); err != nil {
			if err = c.skip(err); err != nil {
				return err
			}
			continue
		}
		if err := c.skip(unix.Fsetxattr(dst, name, value[:n], 0)); err != nil {
			return fmt.Errorf("extended attribute %s: %w", name, err)
		}
	}

	return nil
}

// skip is ignoreNoXattr keeping what it skipped, to be told once for the copy.
func (c *treeCopy) skip(err error) error {
	var errno unix.Errno
	if err != nil && ignoreNoXattr(err) == nil && errors.As(err, &errno) {
		if c.skipped == nil {
			c.skipped = map[unix.Errno]bool{}
		}
		c.skipped[errno] = true
	}

	return ignoreNoXattr(err)
}

// ignoreNoXattr is nil for what a filesystem or its policy answers when it does not take an
// extended attribute: none at all, not this one, not allowed, too large.
func ignoreNoXattr(err error) error {
	for _, errno := range []unix.Errno{unix.ENOTSUP, unix.ENODATA, unix.EOPNOTSUPP, unix.ENOSYS, unix.EPERM, unix.EACCES, unix.ERANGE} {
		if errors.Is(err, errno) {
			return nil
		}
	}

	return err
}
