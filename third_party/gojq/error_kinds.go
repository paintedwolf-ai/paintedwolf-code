package gojq

// ErrorKinds returns the message of a runtime error with the type of each
// value in place of the value, for input that must not be quoted.
func ErrorKinds(err error) string {
	switch e := err.(type) {
	case *expectedObjectError:
		return (&expectedObjectError{kindOf(e.v), keyKind(e.key)}).Error()
	case *expectedArrayError:
		return (&expectedArrayError{kindOf(e.v), keyKind(e.key)}).Error()
	case *iteratorError:
		return (&iteratorError{kindOf(e.v)}).Error()
	case *arrayIndexTooLargeError:
		return "array index too large"
	case *repeatStringTooLargeError:
		return "repeat string result too large"
	case *objectKeyNotStringError:
		return (&objectKeyNotStringError{kindOf(e.v)}).Error()
	case *func0TypeError:
		return (&func0TypeError{e.name, kindOf(e.v)}).Error()
	case *func1TypeError:
		return (&func1TypeError{e.name, kindOf(e.v), kindOf(e.w)}).Error()
	case *func2TypeError:
		return (&func2TypeError{e.name, kindOf(e.v), kindOf(e.w), kindOf(e.x)}).Error()
	case *func0WrapError:
		if e.name == "tonumber" {
			return (&func0WrapError{name: e.name, v: kindOf(e.v)}).Error()
		}
		return (&func0TypeError{e.name, kindOf(e.v)}).Error()
	case *func1WrapError:
		if pathFunctions[e.name] {
			return ErrorKinds(e.err)
		}
		return (&func1TypeError{e.name, kindOf(e.v), kindOf(e.w)}).Error()
	case *func2WrapError:
		if pathFunctions[e.name] {
			return ErrorKinds(e.err)
		}
		return (&func2TypeError{e.name, kindOf(e.v), kindOf(e.w), kindOf(e.x)}).Error()
	case *flattenDepthError:
		return "flatten depth should not be negative"
	case *unaryTypeError:
		return (&unaryTypeError{e.name, kindOf(e.v)}).Error()
	case *binopTypeError:
		return (&binopTypeError{e.name, kindOf(e.l), kindOf(e.r)}).Error()
	case *zeroDivisionError:
		return (&zeroDivisionError{kindOf(e.l), kindOf(e.r)}).Error()
	case *zeroModuloError:
		return (&zeroModuloError{kindOf(e.l), kindOf(e.r)}).Error()
	case *formatRowError:
		return (&formatRowError{e.typ, kindOf(e.v)}).Error()
	case *tryEndError:
		return ErrorKinds(e.err)
	case *invalidPathError:
		return (&invalidPathError{kindOf(e.v)}).Error()
	case *invalidPathIterError:
		return (&invalidPathIterError{kindOf(e.v)}).Error()
	case ValueError:
		return "error raised with " + TypeOf(e.Value())
	case *arrayIndexNegativeError, *arrayIndexNotNumberError, *stringIndexNotNumberError,
		*expectedStartEndError, *lengthMismatchError, *inputNotAllowedError, *funcNotFoundError,
		*timeArrayError, *formatNotFoundError, *tooManyVariableValuesError, *expectedVariableError,
		*variableNotFoundError, *variableNameError, *breakError:
		return err.Error()
	default:
		return "the program stopped with an error"
	}
}

// valueKind stands for a value of which an error may state only the type.
type valueKind string

func kindOf(v any) valueKind {
	if kind, ok := v.(valueKind); ok {
		return kind
	}
	if _, ok := v.(Iter); ok {
		return "iterator"
	}
	return valueKind(TypeOf(v))
}

// keyKind keeps the absence of a key.
func keyKind(key any) any {
	if key == nil {
		return nil
	}
	return kindOf(key)
}
