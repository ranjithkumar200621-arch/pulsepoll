FROM node:22-alpine AS frontend
WORKDIR /app
COPY frontend/package*.json ./
RUN npm ci
COPY frontend/ ./
RUN npm run build

FROM golang:1.26.11-alpine AS backend
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY backend/ ./backend/
COPY --from=frontend /app/dist ./frontend/dist
RUN CGO_ENABLED=0 go build -trimpath -o /pulsepoll .

FROM alpine:3.22
WORKDIR /app
RUN apk add --no-cache ca-certificates
COPY --from=backend /pulsepoll /usr/local/bin/pulsepoll
ENV GIN_MODE=release
USER 65532:65532
EXPOSE 8080
CMD ["pulsepoll"]
