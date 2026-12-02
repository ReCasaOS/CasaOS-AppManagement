package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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

// readFileNoLink reads the regular file p whole, without following a link.
func readFileNoLink(p string) ([]byte, error) {
	dir, err := openDirNoLink(filepath.Dir(p), 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	// O_NONBLOCK: a fifo put there would not hold the read
	fd, err := unix.Openat(dir, filepath.Base(p), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be opened without following a link: %w", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%s is not a file", p)
	}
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

// copyTree copies src onto dst keeping owners, modes, times, extended attributes and links,
// sharing blocks when the filesystem can. A folder is copied as its contents into dst (made when
// missing), dst getting the folder's own owner, mode and times; a file is copied as dst itself,
// which must not exist. Neither side is ever reached through a link. A var so tests can make it fail.
var copyTree = func(ctx context.Context, src, dst string) error {
	sp, err := openDirNoLink(filepath.Dir(src), 0)
	if err != nil {
		return err
	}
	defer unix.Close(sp)
	var st unix.Stat_t
	if err := unix.Fstatat(sp, filepath.Base(src), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}

	dp, err := openDirNoLink(filepath.Dir(dst), 0o755)
	if err != nil {
		return err
	}
	defer unix.Close(dp)

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		if err := unix.Mkdirat(dp, filepath.Base(dst), 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("%s: %w", dst, err)
		}
		return copyFolder(ctx, sp, filepath.Base(src), dp, filepath.Base(dst))
	case unix.S_IFREG:
		return copyEntry(ctx, sp, filepath.Base(src), dp, filepath.Base(dst))
	default:
		return fmt.Errorf("%s is neither a folder nor a file: it is not copied", src)
	}
}

// copyEntry copies the entry sname of the folder sfd as dname in dfd, where nothing is yet.
// Hard links become separate files.
func copyEntry(ctx context.Context, sfd int, sname string, dfd int, dname string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(sfd, sname, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", sname, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		if err := unix.Mkdirat(dfd, dname, 0o700); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		return copyFolder(ctx, sfd, sname, dfd, dname)
	case unix.S_IFREG:
		return copyFile(sfd, sname, dfd, dname)
	case unix.S_IFLNK:
		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(sfd, sname, buf)
		if err != nil {
			return fmt.Errorf("%s: %w", sname, err)
		}
		if err := unix.Symlinkat(string(buf[:n]), dfd, dname); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		// shortcut: a link's extended attributes are not kept, none is known to carry any; keep them when one does
		return keepOwnerAndTimes(dfd, dname, &st)
	case unix.S_IFIFO:
		if err := unix.Mkfifoat(dfd, dname, 0o600); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		// opened to set its mode by its fd: never by name, which could be a link by then
		fd, err := unix.Openat(dfd, dname, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		defer unix.Close(fd)
		if err := keepOwnerAndMode(fd, &st); err != nil {
			return err
		}
		return keepTimes(dfd, dname, &st)
	case unix.S_IFCHR, unix.S_IFBLK:
		// shortcut: a device node keeps the mode mknod leaves (the umask applies): opening a device to set it could act on it; set it by fd if a device's exact mode is ever needed
		if err := unix.Mknodat(dfd, dname, st.Mode, int(st.Rdev)); err != nil {
			return fmt.Errorf("%s: %w", dname, err)
		}
		return keepOwnerAndTimes(dfd, dname, &st)
	default:
		// a socket is made by whoever listens on it
		return nil
	}
}

// copyFolder copies the contents of the folder sname of sfd into dname of dfd, then gives it the
// owner, mode, extended attributes and times of sname.
func copyFolder(ctx context.Context, sfd int, sname string, dfd int, dname string) error {
	src, err := unix.Openat(sfd, sname, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s is not a folder opened without following a link: %w", sname, err)
	}
	defer unix.Close(src)
	dst, err := unix.Openat(dfd, dname, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s is not a folder opened without following a link: %w", dname, err)
	}
	defer unix.Close(dst)
	var st unix.Stat_t
	if err := unix.Fstat(src, &st); err != nil {
		return err
	}

	names, err := folderNames(src)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyEntry(ctx, src, name, dst, name); err != nil {
			return err
		}
	}

	if err := keepOwnerAndMode(dst, &st); err != nil {
		return err
	}
	if err := keepXattrs(src, dst); err != nil {
		return err
	}
	// last: writing into it moved its times
	return keepTimes(dfd, dname, &st)
}

func folderNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	defer f.Close()

	return f.Readdirnames(-1)
}

func copyFile(sfd int, sname string, dfd int, dname string) error {
	// O_NONBLOCK: a fifo put there since the stat would not hold the copy
	in, err := unix.Openat(sfd, sname, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s cannot be opened without following a link: %w", sname, err)
	}
	defer unix.Close(in)
	var st unix.Stat_t
	if err := unix.Fstat(in, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%s is no longer a file", sname)
	}
	out, err := unix.Openat(dfd, dname, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("%s: %w", dname, err)
	}
	defer unix.Close(out)

	if err := copyData(in, out); err != nil {
		return fmt.Errorf("%s: %w", sname, err)
	}
	if err := keepOwnerAndMode(out, &st); err != nil {
		return err
	}
	if err := keepXattrs(in, out); err != nil {
		return err
	}
	return keepTimes(dfd, dname, &st)
}

// copyData shares the blocks when the filesystem can, else copies in the kernel, else by hand.
func copyData(in, out int) error {
	if unix.IoctlFileClone(out, in) == nil {
		return nil
	}
	for {
		n, err := unix.CopyFileRange(in, nil, out, nil, 1<<30, 0)
		if err == nil && n == 0 {
			return nil
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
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

func keepOwnerAndTimes(dir int, name string, st *unix.Stat_t) error {
	if err := unix.Fchownat(dir, name, int(st.Uid), int(st.Gid), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	return keepTimes(dir, name, st)
}

func keepTimes(dir int, name string, st *unix.Stat_t) error {
	if err := unix.UtimesNanoAt(dir, name, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	return nil
}

// keepXattrs copies the extended attributes of src onto dst, as far as dst's filesystem takes them.
func keepXattrs(src, dst int) error {
	size, err := unix.Flistxattr(src, nil)
	if err != nil || size == 0 {
		return ignoreNoXattr(err)
	}
	list := make([]byte, size)
	if size, err = unix.Flistxattr(src, list); err != nil {
		return ignoreNoXattr(err)
	}
	for _, name := range strings.Split(strings.TrimRight(string(list[:size]), "\x00"), "\x00") {
		n, err := unix.Fgetxattr(src, name, nil)
		if err != nil {
			if err = ignoreNoXattr(err); err != nil {
				return err
			}
			continue
		}
		value := make([]byte, n)
		if n, err = unix.Fgetxattr(src, name, value); err != nil {
			if err = ignoreNoXattr(err); err != nil {
				return err
			}
			continue
		}
		if err := ignoreNoXattr(unix.Fsetxattr(dst, name, value[:n], 0)); err != nil {
			return fmt.Errorf("extended attribute %s: %w", name, err)
		}
	}

	return nil
}

func ignoreNoXattr(err error) error {
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}

	return err
}
