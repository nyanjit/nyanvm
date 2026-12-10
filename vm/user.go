package vm

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// guestCredentials returns the credentials for an OCI image's User field
// (user, uid, user:group, uid:gid ...), looked up in the guest's
// /etc/passwd and /etc/group as container runtimes do: a user's primary
// group comes from passwd unless given, and supplementary groups from
// group (the primary one included, as Docker does). Root keeps all
// capabilities; other users get none.
func guestCredentials(ctx context.Context, vfsObj *vfs.VirtualFilesystem, root vfs.VirtualDentry, rootCreds *auth.Credentials, spec string) (*auth.Credentials, error) {
	if spec == "" || spec == "root" || spec == "0" || spec == "0:0" {
		return rootCreds, nil
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	passwd := readGuestFile(ctx, vfsObj, root, rootCreds, "/etc/passwd")
	groups := readGuestFile(ctx, vfsObj, root, rootCreds, "/etc/group")
	var uid, gid uint32
	var userName string
	if n, err := strconv.ParseUint(userPart, 10, 32); err == nil {
		uid = uint32(n)
		if e := findEntry(passwd, 2, userPart); e != nil {
			userName = e[0]
			g, _ := strconv.ParseUint(e[3], 10, 32)
			gid = uint32(g)
		}
	} else {
		e := findEntry(passwd, 0, userPart)
		if e == nil {
			return nil, fmt.Errorf("vm: user %q not in /etc/passwd", userPart)
		}
		userName = e[0]
		u, _ := strconv.ParseUint(e[2], 10, 32)
		g, _ := strconv.ParseUint(e[3], 10, 32)
		uid, gid = uint32(u), uint32(g)
	}
	if hasGroup {
		if n, err := strconv.ParseUint(groupPart, 10, 32); err == nil {
			gid = uint32(n)
		} else if e := findEntry(groups, 0, groupPart); e != nil {
			g, _ := strconv.ParseUint(e[2], 10, 32)
			gid = uint32(g)
		} else {
			return nil, fmt.Errorf("vm: group %q not in /etc/group", groupPart)
		}
	}
	// The primary group is a supplementary group too, as in Docker.
	extra := []auth.KGID{auth.KGID(gid)}
	if userName != "" {
		for _, line := range bytes.Split(groups, []byte("\n")) {
			f := strings.Split(string(line), ":")
			if len(f) < 4 {
				continue
			}
			for _, m := range strings.Split(f[3], ",") {
				if m == userName {
					if g, err := strconv.ParseUint(f[2], 10, 32); err == nil && uint32(g) != gid {
						extra = append(extra, auth.KGID(g))
					}
				}
			}
		}
	}
	userns := rootCreds.UserNamespace
	if uid == 0 {
		c := auth.NewRootCredentials(userns)
		c.RealKGID, c.EffectiveKGID, c.SavedKGID = auth.KGID(gid), auth.KGID(gid), auth.KGID(gid)
		c.ExtraKGIDs = extra
		return c, nil
	}
	return auth.NewUserCredentials(auth.KUID(uid), auth.KGID(gid), extra, nil, userns), nil
}

// findEntry returns the colon-separated fields of the first line of a
// passwd or group file whose field col is key.
func findEntry(file []byte, col int, key string) []string {
	for _, line := range bytes.Split(file, []byte("\n")) {
		f := strings.Split(string(line), ":")
		if len(f) > max(col, 3) && f[col] == key {
			return f
		}
	}
	return nil
}

// readGuestFile reads a small file of the guest's root, or returns nil.
func readGuestFile(ctx context.Context, vfsObj *vfs.VirtualFilesystem, root vfs.VirtualDentry, creds *auth.Credentials, path string) []byte {
	fd, err := vfsObj.OpenAt(ctx, creds, &vfs.PathOperation{Root: root, Start: root, Path: fspathParse(path), FollowFinalSymlink: true}, &vfs.OpenOptions{Flags: linux.O_RDONLY})
	if err != nil {
		return nil
	}
	defer fd.DecRef(ctx)
	var out []byte
	buf := make([]byte, 16<<10)
	for len(out) < 1<<20 {
		n, err := fd.Read(ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{})
		out = append(out, buf[:n]...)
		if err != nil || n == 0 {
			if err != nil && err != io.EOF {
				return out
			}
			break
		}
	}
	return out
}
