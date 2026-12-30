package registry

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/seaburr/picopaas/server/internal/pyval"
)

// namedUser is the uid a pod gets when the image names its user, because Kubernetes can't tell that a name isn't root.
const namedUser = 10001

// Refused is why an image may not run here, worded for its owner.
type Refused string

func (r Refused) Error() string { return string(r) }

// Check applies the platform's rules to an image. It returns the uid to run it as; none when the image has a numeric one.
func Check(i Info, maxBytes int64) (uid sql.NullInt64, err error) {
	user, _, _ := strings.Cut(i.User, ":")
	user = pyval.Strip(user)
	if strings.Trim(user, "0") == "" || user == "root" {
		return uid, Refused("Image runs as root, which isn't allowed. Add USER 10001 to your Dockerfile, rebuild, and push again.")
	}
	if i.Size > maxBytes {
		const mib = 1 << 20
		return uid, Refused(fmt.Sprintf("Image is %d MB; the limit is %d MB. Slim it down (for example a -slim or alpine base, or a multi-stage build).",
			(i.Size-1)/mib+1, maxBytes/mib))
	}
	if strings.Trim(user, "0123456789") != "" {
		uid = sql.NullInt64{Int64: namedUser, Valid: true}
	}
	return uid, nil
}
