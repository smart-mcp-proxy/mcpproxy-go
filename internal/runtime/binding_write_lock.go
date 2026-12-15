package runtime

import "sync"

// bindingWriteLock is the runtime's binding-write mutex (Spec 108-f D3)
// with a hook that runs while the lock is still held, right before it is
// released. Spec 149 slice 2 uses the hook to bring the policy document's
// credential bindings in line with the credential stores after every
// binding write (policy_bindings.go), so every path that writes a
// stored pin under this lock makes its policy revision before any other
// writer can run and before its caller sees a result.
type bindingWriteLock struct {
	mu           sync.Mutex
	beforeUnlock func()
}

func (l *bindingWriteLock) Lock() { l.mu.Lock() }

func (l *bindingWriteLock) Unlock() {
	if f := l.beforeUnlock; f != nil {
		f()
	}
	l.mu.Unlock()
}

// TryLock acquires the lock when it is free.
func (l *bindingWriteLock) TryLock() bool { return l.mu.TryLock() }
