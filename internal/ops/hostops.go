package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"exec-appadministration/internal/state"
)

// Lista cerrada de operaciones de host. Cada una se corresponde con una unidad/script
// predefinido en el host (ver deploy/systemd).
var HostOpNames = []string{"docker-prune", "reboot", "shutdown", "refresh-images", "run-backup", "restore-test"}

func ValidHostOp(op string) bool {
	for _, n := range HostOpNames {
		if n == op {
			return true
		}
	}
	return false
}

// HostOps es el puerto hacia el host. Trigger solicita la operación (no espera a que termine).
type HostOps interface {
	Trigger(ctx context.Context, op, requestID string) error
}

// SignalDir implementa HostOps escribiendo /run/platform-ops/<op>; un .path unit de systemd
// del host lo consume y arranca platform-op@<op>.service (con --no-block implícito).
type SignalDir struct{ Dir string }

var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func ValidRequestID(s string) bool { return requestIDRe.MatchString(s) }

func (s SignalDir) Trigger(_ context.Context, op, requestID string) error {
	if !ValidHostOp(op) {
		return fmt.Errorf("operación de host no permitida: %q", op)
	}
	if !ValidRequestID(requestID) {
		return errors.New("requestId inválido")
	}
	if st, err := os.Stat(s.Dir); err != nil || !st.IsDir() {
		return fmt.Errorf("directorio de señales no disponible: %s", s.Dir)
	}
	target := filepath.Join(s.Dir, op)
	if _, err := os.Lstat(target); err == nil {
		return errors.New("operación ya solicitada y pendiente de consumir")
	}
	body := fmt.Sprintf("requestId=%s\nat=%s\n", requestID, time.Now().UTC().Format(time.RFC3339))
	return state.WriteFileAtomic(target, []byte(body), 0o660)
}
