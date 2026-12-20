//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>

static CFMutableDictionaryRef newClaudeKeychainQuery(void) {
	CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(query, kSecAttrService, CFSTR("io.usageflow.claude"));
	CFDictionarySetValue(query, kSecAttrAccount, CFSTR("claude-installation-v1"));
	return query;
}

static OSStatus loadClaudeConnection(CFDataRef *data) {
	CFMutableDictionaryRef query = newClaudeKeychainQuery();
	CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue);
	CFTypeRef result = NULL;
	OSStatus status = SecItemCopyMatching(query, &result);
	CFRelease(query);
	if (status == errSecSuccess) {
		*data = (CFDataRef)result;
	}
	return status;
}

static OSStatus saveClaudeConnection(const UInt8 *value, CFIndex length) {
	CFMutableDictionaryRef query = newClaudeKeychainQuery();
	CFDataRef data = CFDataCreate(kCFAllocatorDefault, value, length);
	const void *keys[] = { kSecValueData };
	const void *values[] = { data };
	CFDictionaryRef changes = CFDictionaryCreate(kCFAllocatorDefault, keys, values, 1,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	OSStatus status = SecItemUpdate(query, changes);
	if (status == errSecItemNotFound) {
		CFDictionarySetValue(query, kSecValueData, data);
		status = SecItemAdd(query, NULL);
		if (status == errSecDuplicateItem) {
			CFDictionaryRemoveValue(query, kSecValueData);
			status = SecItemUpdate(query, changes);
		}
	}
	CFRelease(changes);
	CFRelease(data);
	CFRelease(query);
	return status;
}

static OSStatus deleteClaudeConnection(void) {
	CFMutableDictionaryRef query = newClaudeKeychainQuery();
	OSStatus status = SecItemDelete(query);
	CFRelease(query);
	return status;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

func loadKeychainConnection() ([]byte, error) {
	var data C.CFDataRef
	status := C.loadClaudeConnection(&data)
	switch status {
	case C.errSecItemNotFound:
		return nil, errMissingConnection
	case C.errSecSuccess:
		defer C.CFRelease(C.CFTypeRef(data))
		length := C.CFDataGetLength(data)
		if length < 1 || length > 8192 {
			return nil, errors.New("the saved UsageFlow Claude connection has an invalid size")
		}
		return C.GoBytes(unsafe.Pointer(C.CFDataGetBytePtr(data)), C.int(length)), nil
	default:
		return nil, fmt.Errorf("could not read the macOS Keychain (status %d)", status)
	}
}

func saveKeychainConnection(data []byte) error {
	if len(data) == 0 {
		return errors.New("cannot save an empty UsageFlow Claude connection")
	}
	status := C.saveClaudeConnection((*C.UInt8)(unsafe.Pointer(&data[0])), C.CFIndex(len(data)))
	if status != C.errSecSuccess {
		return fmt.Errorf("could not save the UsageFlow Claude connection in macOS Keychain (status %d)", status)
	}
	return nil
}

func deleteKeychainConnection() error {
	status := C.deleteClaudeConnection()
	if status != C.errSecSuccess && status != C.errSecItemNotFound {
		return fmt.Errorf("could not remove the UsageFlow Claude connection from macOS Keychain (status %d)", status)
	}
	return nil
}
