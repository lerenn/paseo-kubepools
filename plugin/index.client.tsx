import type { PluginClientContext, PluginSidebarItemProps } from "@getpaseo/plugin/client";
import { SidebarRow } from "@getpaseo/plugin/client/ui";
import { KubePoolsScreen } from "./client/screen.js";
import { ExecutionField } from "./client/execution.js";

import { kubernetesIcon, PoolWorkspaceBadge } from "./client/workspace-badge.js";

const productTitle = "KubePools";

function Sidebar(props: PluginSidebarItemProps) {
  return (
    <SidebarRow
      icon="Boxes"
      label={productTitle}
      active={props.currentScreen?.screenId === "sandbox"}
      onPress={() => props.openScreen({ screenId: "sandbox" })}
    />
  );
}

export default function contribute(client: PluginClientContext) {
  const execution = client.addNewWorkspaceItem({ id: "execution", Component: ExecutionField });
  const screen = client.addScreen({ id: "sandbox", title: productTitle, Component: KubePoolsScreen });
  const sidebar = client.addSidebarHeaderItem({ id: "sandbox", title: productTitle, Component: Sidebar });
  const badge = client.addWorkspaceRowBadgeItem({
    id: "sandbox-profile", title: "Pool", icon: kubernetesIcon, Component: PoolWorkspaceBadge,
  });
  return () => {
    badge();
    execution();
    sidebar();
    screen();
  };
}
