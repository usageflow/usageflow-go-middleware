//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>

static CFMutableDictionaryRef newCodexKeychainQuery(void) {
	CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(query, kSecAttrService, CFSTR("io.usageflow.codex"));
	CFDictionarySetValue(query, kSecAttrAccount, CFSTR("codex-installation-v1"));
	return query;
}

static OSStatus loadCodexConnection(CFDataRef *data) {
	CFMutableDictionaryRef query = newCodexKeychainQuery();
	CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue);
	CFTypeRef result = NULL;
	OSStatus status = SecItemCopyMatching(query, &result);
	CFRelease(query);
	if (status == errSecSuccess) {
		*data = (CFDataRef)result;
	}
	return status;
}

static OSStatus saveCodexConnection(const UInt8 *value, CFIndex length) {
	CFMutableDictionaryRef query = newCodexKeychainQuery();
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

static OSStatus deleteCodexConnection(void) {
	CFMutableDictionaryRef query = newCodexKeychainQuery();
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
	status := C.loadCodexConnection(&data)
	switch status {
	case C.errSecItemNotFound:
		return nil, errMissingConnection
	case C.errSecSuccess:
		defer C.CFRelease(C.CFTypeRef(data))
		length := C.CFDataGetLength(data)
		if length < 1 || length > 8192 {
			return nil, errors.New("the saved UsageFlow Codex connection has an invalid size")
		}
		return C.GoBytes(unsafe.Pointer(C.CFDataGetBytePtr(data)), C.int(length)), nil
	default:
		return nil, fmt.Errorf("could not read the macOS Keychain (status %d)", status)
	}
}

func saveKeychainConnection(data []byte) error {
	if len(data) == 0 {
		return errors.New("cannot save an empty UsageFlow Codex connection")
	}
	status := C.saveCodexConnection((*C.UInt8)(unsafe.Pointer(&data[0])), C.CFIndex(len(data)))
	if status != C.errSecSuccess {
		return fmt.Errorf("could not save the UsageFlow Codex connection in macOS Keychain (status %d)", status)
	}
	return nil
}

func deleteKeychainConnection() error {
	status := C.deleteCodexConnection()
	if status != C.errSecSuccess && status != C.errSecItemNotFound {
		return fmt.Errorf("could not remove the UsageFlow Codex connection from macOS Keychain (status %d)", status)
	}
	return nil
}
