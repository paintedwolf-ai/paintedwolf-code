package linuxbus

// Standard D-Bus error names from the specification's
// org.freedesktop.DBus.Error namespace. This file defines them; every
// classifier and reply that names one reads it from here.
const (
	ErrorAccessDenied                     = "org.freedesktop.DBus.Error.AccessDenied"
	ErrorAuthFailed                       = "org.freedesktop.DBus.Error.AuthFailed"
	ErrorDisconnected                     = "org.freedesktop.DBus.Error.Disconnected"
	ErrorInteractiveAuthorizationRequired = "org.freedesktop.DBus.Error.InteractiveAuthorizationRequired"
	ErrorInvalidArgs                      = "org.freedesktop.DBus.Error.InvalidArgs"
	ErrorNameHasNoOwner                   = "org.freedesktop.DBus.Error.NameHasNoOwner"
	ErrorNotSupported                     = "org.freedesktop.DBus.Error.NotSupported"
	ErrorServiceUnknown                   = "org.freedesktop.DBus.Error.ServiceUnknown"
	ErrorUnknownInterface                 = "org.freedesktop.DBus.Error.UnknownInterface"
	ErrorUnknownMethod                    = "org.freedesktop.DBus.Error.UnknownMethod"
)
