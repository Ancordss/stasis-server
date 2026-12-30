# Server owns Instances via Docker Engine API

The Server is a single service per Host and manages Redroid Instances directly with the Docker Engine API (create, list, start, pause, stop), using labels and one `/data` volume per Instance. Declaring Instances in `docker-compose.yml` is discarded because it would only describe a fixed Instance and block fast-switch multi-instance support (Pro) and API provisioning. In Phase 1 the Server provisions one default Instance from configuration; compose only deploys the Server (with an optional development profile for Redroid).
