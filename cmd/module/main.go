package main

/*
#cgo LDFLAGS: -lpam
#include <stdlib.h>
#include <security/pam_appl.h>
#include <security/pam_modules.h>

// Helper function to call the PAM conversation function.
// Marked as static inline to ensure internal linkage.
static inline int call_conv(struct pam_conv *conv, int num_msg,
              const struct pam_message **msg,
              struct pam_response **resp) {
    return conv->conv(num_msg, msg, resp, conv->appdata_ptr);
}

// Define typedefs so that the argv parameters in our exported Go functions
// have the same type as in the PAM headers.
typedef const char *cString;
typedef cString *cStringArray;
*/
import "C"
import (
	"fmt"
	"log/syslog"
	"sync"
	"unsafe"

	"locker/internal/access"
)

// syslogTag identifies this module's messages in the system log.
const syslogTag = "pam_locker"

// moduleLogger sends module diagnostics to syslog. It never writes to the
// host process's stdout or stderr, and silently discards messages when syslog
// is unavailable. The syslog connection is only opened when the first message
// is written, so PAM calls that log nothing never dial /dev/log.
type moduleLogger struct {
	mu     sync.Mutex
	w      *syslog.Writer
	dialed bool
	debug  bool
}

// newLogger returns a logger for one PAM call. Debug messages are only
// emitted when debug is true.
func newLogger(debug bool) *moduleLogger {
	return &moduleLogger{debug: debug}
}

// writer returns the syslog writer, opening it on first use. It returns nil
// when syslog is unavailable; the dial is attempted at most once. The caller
// must hold l.mu.
func (l *moduleLogger) writer() *syslog.Writer {
	if !l.dialed {
		l.dialed = true
		w, err := syslog.New(syslog.LOG_AUTHPRIV|syslog.LOG_NOTICE, syslogTag)
		if err == nil {
			l.w = w
		}
	}
	return l.w
}

// Close releases the syslog connection if one was opened.
func (l *moduleLogger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w != nil {
		_ = l.w.Close() // Nothing useful can be done if closing fails.
		l.w = nil
	}
}

// Warningf logs a message at warning priority.
func (l *moduleLogger) Warningf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.writer(); w != nil {
		_ = w.Warning(fmt.Sprintf(format, args...)) // Logging is best effort.
	}
}

// Debugf logs a message at debug priority when debugging is enabled.
func (l *moduleLogger) Debugf(format string, args ...any) {
	if !l.debug {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.writer(); w != nil {
		_ = w.Debug(fmt.Sprintf(format, args...)) // Logging is best effort.
	}
}

// recoverPanic converts a panic in an exported PAM function into
// PAM_SERVICE_ERR so that it never aborts the host process, and logs it to
// syslog. It must be deferred directly, before anything that may panic.
//
// PAM_SERVICE_ERR only denies the login when the module is configured as
// "required" or "requisite" in the account stack. Under "optional" or
// "sufficient" PAM ignores the failure and the login proceeds, so a panic
// would fail open; installations must use "required".
func recoverPanic(fn string, ret *C.int) {
	if r := recover(); r != nil {
		log := newLogger(false)
		defer log.Close()
		log.Warningf("%s: recovered from panic: %v", fn, r)
		*ret = C.PAM_SERVICE_ERR
	}
}

// getArgs converts the C argv array into a Go []string.
// It safely handles the case where no arguments are provided.
func getArgs(argc C.int, argv C.cStringArray) []string {
	count := int(argc)
	if count <= 0 || argv == nil {
		return nil
	}
	args := unsafe.Slice((**C.char)(unsafe.Pointer(argv)), count)
	out := make([]string, 0, count)
	for _, s := range args {
		if s != nil {
			out = append(out, C.GoString(s))
		}
	}
	return out
}

// debugEnabled checks if the "debug" argument was passed.
func debugEnabled(argc C.int, argv C.cStringArray) bool {
	for _, arg := range getArgs(argc, argv) {
		if arg == "debug" {
			return true
		}
	}
	return false
}

// sendMessage uses the PAM conversation function to send a message to the user.
func sendMessage(pamh *C.pam_handle_t, message string) C.int {
	// Retrieve the conversation pointer from the PAM context.
	var conv *C.struct_pam_conv
	ret := C.pam_get_item(pamh, C.PAM_CONV, (*unsafe.Pointer)(unsafe.Pointer(&conv)))
	if ret != C.PAM_SUCCESS {
		return ret
	}
	if conv == nil || conv.conv == nil {
		return C.PAM_CONV_ERR
	}

	// Create the C string for the message.
	cMsg := C.CString(message)
	defer C.free(unsafe.Pointer(cMsg))

	// Allocate the message in C memory so that no Go pointer is passed to C
	// inside C memory.
	pamMsg := (*C.struct_pam_message)(C.calloc(1, C.size_t(unsafe.Sizeof(C.struct_pam_message{}))))
	if pamMsg == nil {
		return C.PAM_BUF_ERR
	}
	defer C.free(unsafe.Pointer(pamMsg))
	pamMsg.msg_style = C.PAM_TEXT_INFO
	pamMsg.msg = cMsg

	// Allocate C memory for the array of one message pointer.
	msgsPtr := (**C.struct_pam_message)(C.malloc(C.size_t(unsafe.Sizeof((*C.struct_pam_message)(nil)))))
	if msgsPtr == nil {
		return C.PAM_BUF_ERR
	}
	defer C.free(unsafe.Pointer(msgsPtr))
	*msgsPtr = pamMsg

	var resp *C.struct_pam_response

	// Call the conversation function using the C-allocated pointer.
	ret = C.call_conv(conv, 1, msgsPtr, &resp)

	// Free the response array and the response string it may hold; the
	// module owns both once the conversation function returns.
	if resp != nil {
		if resp.resp != nil {
			C.free(unsafe.Pointer(resp.resp))
		}
		C.free(unsafe.Pointer(resp))
	}
	return ret
}

// Exported PAM function for setting credentials.

//export pam_sm_setcred
func pam_sm_setcred(pamh *C.pam_handle_t, flags C.int, argc C.int, argv C.cStringArray) (ret C.int) {
	defer recoverPanic("pam_sm_setcred", &ret)
	log := newLogger(debugEnabled(argc, argv))
	defer log.Close()

	log.Debugf("pam_sm_setcred has been called")
	return C.PAM_SUCCESS
}

// Exported PAM function for account management.
// This is typically called to enforce account restrictions after authentication.

//export pam_sm_acct_mgmt
func pam_sm_acct_mgmt(pamh *C.pam_handle_t, flags C.int, argc C.int, argv C.cStringArray) (ret C.int) {
	defer recoverPanic("pam_sm_acct_mgmt", &ret)
	log := newLogger(debugEnabled(argc, argv))
	defer log.Close()

	log.Debugf("pam_sm_acct_mgmt has been called")

	prompt := C.CString("Username: ")
	defer C.free(unsafe.Pointer(prompt))

	var pUsername *C.char
	if rc := C.pam_get_user(pamh, &pUsername, prompt); rc != C.PAM_SUCCESS {
		log.Warningf("pam_get_user failed: %d", int(rc))
		return rc
	}
	if pUsername == nil {
		log.Warningf("pam_get_user returned no user")
		return C.PAM_USER_UNKNOWN
	}

	// Convert the C string to a Go string.
	username := C.GoString(pUsername)

	// Check access policy.
	checker := access.NewChecker(access.WithLogger(log.Warningf), access.WithDebugLogger(log.Debugf))
	approved, reason := checker.CheckAccess(username)
	if approved {
		log.Debugf("access granted to %q", username)
		return C.PAM_SUCCESS
	}

	log.Debugf("access denied to %q", username)

	// Send a message to the user explaining why access was denied
	if rc := sendMessage(pamh, reason); rc != C.PAM_SUCCESS {
		log.Warningf("failed to send lock notice to %q: %d", username, int(rc))
	}

	return C.PAM_PERM_DENIED
}

// Exported PAM function for authentication.
// It always returns PAM_SUCCESS; access is enforced in pam_sm_acct_mgmt.

//export pam_sm_authenticate
func pam_sm_authenticate(pamh *C.pam_handle_t, flags C.int, argc C.int, argv C.cStringArray) (ret C.int) {
	defer recoverPanic("pam_sm_authenticate", &ret)
	log := newLogger(debugEnabled(argc, argv))
	defer log.Close()

	log.Debugf("pam_sm_authenticate has been called")

	// Nothing happens in here because this function is only called on SSH connections if the user is
	// not using a key to authenticate. Key based authentication bypasses the auth portion of the PAM flow.
	// In order to get consistent behavior, we need to use the account management function to enforce access
	// restrictions.
	return C.PAM_SUCCESS
}

// Exported PAM session function for opening a session.
// This function is called during session setup (after successful authentication).

//export pam_sm_open_session
func pam_sm_open_session(pamh *C.pam_handle_t, flags C.int, argc C.int, argv C.cStringArray) (ret C.int) {
	defer recoverPanic("pam_sm_open_session", &ret)
	log := newLogger(debugEnabled(argc, argv))
	defer log.Close()

	log.Debugf("pam_sm_open_session has been called")

	checker := access.NewChecker(access.WithLogger(log.Warningf), access.WithDebugLogger(log.Debugf))
	if warning := checker.CheckWarning(); warning != "" {
		if rc := sendMessage(pamh, warning); rc != C.PAM_SUCCESS {
			log.Warningf("failed to send lock warning: %d", int(rc))
		}
	}

	return C.PAM_SUCCESS
}

// Exported PAM session function for closing a session.
// This function is called when the user logs out or the session is otherwise terminated.

//export pam_sm_close_session
func pam_sm_close_session(pamh *C.pam_handle_t, flags C.int, argc C.int, argv C.cStringArray) (ret C.int) {
	defer recoverPanic("pam_sm_close_session", &ret)
	log := newLogger(debugEnabled(argc, argv))
	defer log.Close()

	log.Debugf("pam_sm_close_session has been called")
	return C.PAM_SUCCESS
}

// main is required for buildmode=c-shared.
func main() {}
