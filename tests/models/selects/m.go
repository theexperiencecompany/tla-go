// Package selects checks select, a closed channel and a default case.
package selects

var got string

//tla:calls 1
func Run() {
	a, b, stop := make(chan int, 1), make(chan string, 1), make(chan struct{})
	a <- 1
	go func() { b <- "b" }()
	go close(stop)
	for got == "" {
		select {
		case v, ok := <-a:
			if v != 1 || !ok {
				panic("wrong value")
			}
			got = "a"
		case s := <-b:
			got = s
		case <-stop:
			got = "stop"
		}
	}
	select {
	case <-make(chan int):
		panic("an empty channel was ready")
	default:
	}
}

func NeverStops() bool { return got != "stop" }
