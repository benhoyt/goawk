// Examples for GoAWK Lexer

package lexer_test

import (
	"fmt"

	"github.com/benhoyt/goawk/lexer"
)

func Example() {
	lex := lexer.NewLexer([]byte(`$0 { print $1 }`))
	for {
		pos, tok, val := lex.Scan()
		if tok == lexer.EOF {
			break
		}
		fmt.Printf("%s %s %q\n", pos, tok, val)
	}
	// Output:
	// 1:1 $ ""
	// 1:2 number "0"
	// 1:4 { ""
	// 1:6 print ""
	// 1:12 $ ""
	// 1:13 number "1"
	// 1:15 } ""
}
