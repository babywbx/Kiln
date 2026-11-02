package config

func StripJSONC(in []byte) []byte {
	out := make([]byte, 0, len(in))
	i := 0
	n := len(in)
	inString := false
	escape := false
	for i < n {
		c := in[i]
		if inString {
			out = append(out, c)
			if escape {
				escape = false
			} else if c == '\\' {
				escape = true
			} else if c == '"' {
				inString = false
			}
			i++
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			i++
			continue
		}
		if c == '/' && i+1 < n {
			if in[i+1] == '/' {
				i += 2
				for i < n && in[i] != '\n' {
					i++
				}
				continue
			}
			if in[i+1] == '*' {
				i += 2
				for i+1 < n && (in[i] != '*' || in[i+1] != '/') {
					i++
				}
				if i+1 < n {
					i += 2
				}
				continue
			}
		}
		if c == '}' || c == ']' {
			k := len(out) - 1
			for k >= 0 && (out[k] == ' ' || out[k] == '\t' || out[k] == '\n' || out[k] == '\r') {
				k--
			}
			if k >= 0 && out[k] == ',' {
				copy(out[k:], out[k+1:])
				out = out[:len(out)-1]
			}
		}
		out = append(out, c)
		i++
	}
	return out
}
