package main

import (
	"time"

	"github.com/codefly-dev/service-python/pkg/hop"
)

// hopEntry is the ASGI entry uvicorn and the image's CMD serve: it wraps
// src.main:app in src.hop.HopAdmission, and this agent rewrites it on every
// create, sync, update, start and image build (service-python pkg/hop).
var hopEntry = hop.Entry{Agent: "python-fastapi", Server: "uvicorn"}

// hopStackRequiredFrom is the date this agent stops warning about a service
// with no admission stack and refuses it. The hop's admission reached this
// agent's scaffold in v0.0.127, and the services created before it migrate by
// hand. The date is stated here, in docs/hop-migration.md and in the warning
// itself, so a service owner reads the same date wherever they meet it.
var hopStackRequiredFrom = time.Date(2027, time.February, 1, 0, 0, 0, 0, time.UTC)

// hopPolicy is how Init, Start, Build and Deploy answer a project without the
// stack the entry imports.
var hopPolicy = hop.Policy{RequiredFrom: hopStackRequiredFrom, Migration: "docs/hop-migration.md"}
