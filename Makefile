BINARY := mr-guard

.PHONY: build test vet fmt run clean

build:
	go build -o $(BINARY) .

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

run: build
	./$(BINARY) -base $${BASE:-origin/main} -head $${HEAD:-HEAD}

clean:
	rm -f $(BINARY)
