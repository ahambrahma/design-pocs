package main

import (
	"fmt"
)

func main() {
	bitCask, err := Open(".")
	if err != nil {
		fmt.Println("Error opening store:", err)
		return
	}
	defer bitCask.Close()
	// bitCask.Put([]byte("Hello"), []byte("World"))
	// bitCask.Get([]byte("Hello"))
	// // bitCask.Delete([]byte("Hello"))
	// bitCask.Get([]byte("Hello"))

	for i := range 10000 {
		str := fmt.Sprint(i)
		bitCask.Put([]byte(str), []byte(str))
		bitCask.Get([]byte(str))
	}

	// bitCask.Merge()
	// bitCask.Merge()

}
