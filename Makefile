.PHONY: build clean

build:
	go build -o ./bin/flip ./cmd/flip/

clean:
	rm -f ./bin/flip