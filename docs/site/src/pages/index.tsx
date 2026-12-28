import React from "react";
import { Redirect } from "@docusaurus/router";
import useBaseUrl from "@docusaurus/useBaseUrl";

// The whole host is the docs site; land on the platform overview.
export default function Home(): React.JSX.Element {
  const target = useBaseUrl("/introduction/platform-overview");
  return <Redirect to={target} />;
}
