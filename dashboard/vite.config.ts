import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

export default defineConfig({
	plugins: [react()],
	server: {
		// Dev proxy: the SPA calls same-origin /v1 and /auth; proxy to a
		// local solti-api (compose mirrors this with nginx, spec §10.1).
		proxy: {
			"/v1": "http://localhost:8080",
			"/auth": "http://localhost:8080",
		},
	},
});
