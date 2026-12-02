FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /reports-api .

FROM alpine:3.22
COPY --from=build /reports-api /reports-api
EXPOSE 8001
ENTRYPOINT ["/reports-api"]
