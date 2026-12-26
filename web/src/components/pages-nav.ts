// The console's pages for a project and for a tenant, in the sidebar's
// groups. The sidebar and the command palette both list them from here, so
// a page joins both when it is added.

import { Activity, ArrowRightLeft, AtSign, Box, Disc3, Folders, Globe, HardDrive, KeyRound, LayoutGrid, Network, Receipt, Route, Server, ShieldCheck, Terminal, Users, Waypoints, type LucideIcon } from "lucide-react";

export type PageLink = { label: string; icon: LucideIcon; to: string };

export type PageSection = { group?: string; items: PageLink[] };

/** A project's pages; the first is its overview, at the project's own path. */
export function projectPages(project: string): PageSection[] {
  const base = `/projects/${project}`;
  return [
    {
      items: [
        { label: "Overview", icon: LayoutGrid, to: base },
        { label: "Usage", icon: Activity, to: `${base}/usage` },
      ],
    },
    {
      group: "Compute",
      items: [
        { label: "Containers", icon: Box, to: `${base}/containers` },
        { label: "Virtual machines", icon: Server, to: `${base}/vms` },
      ],
    },
    {
      group: "Storage",
      items: [
        { label: "Disks", icon: HardDrive, to: `${base}/disks` },
        { label: "File shares", icon: Folders, to: `${base}/file-shares` },
        { label: "Images", icon: Disc3, to: `${base}/images` },
      ],
    },
    {
      group: "Network",
      items: [
        { label: "Networks", icon: Network, to: `${base}/networks` },
        { label: "Security groups", icon: ShieldCheck, to: `${base}/security-groups` },
        { label: "Addresses", icon: Globe, to: `${base}/addresses` },
        { label: "Public endpoints", icon: Waypoints, to: `${base}/public-endpoints` },
        { label: "Port forwards", icon: ArrowRightLeft, to: `${base}/port-forwards` },
      ],
    },
    {
      group: "Access",
      items: [
        { label: "Secrets", icon: KeyRound, to: `${base}/secrets` },
        { label: "Members", icon: Users, to: `${base}/members` },
        { label: "Service tokens", icon: Terminal, to: `${base}/service-tokens` },
      ],
    },
  ];
}

/**
 * The platform's pages, listed only to those who hold their permission;
 * Billing only to whoever reads every tenant's billing, IPv4 pools only to
 * whoever lists them (network.ipv4pools.list at the platform).
 */
export function platformPages(billing = false, pools = false): PageSection[] {
  return [
    {
      group: "Platform",
      items: [
        { label: "Overview", icon: LayoutGrid, to: "/platform" },
        { label: "Nodes", icon: Server, to: "/platform/nodes" },
        ...(pools ? [{ label: "IPv4 pools", icon: Route, to: "/platform/ipv4-pools" }] : []),
        ...(billing ? [{ label: "Billing", icon: Receipt, to: "/platform/billing" }] : []),
      ],
    },
  ];
}

/** A tenant's own pages. */
export function tenantPages(tenant: string): PageSection[] {
  const base = `/tenants/${tenant}`;
  return [
    { items: [{ label: "Overview", icon: LayoutGrid, to: base }] },
    { group: "Network", items: [{ label: "Domains", icon: AtSign, to: `${base}/domains` }] },
    { group: "Access", items: [{ label: "Members", icon: Users, to: `${base}/members` }] },
    { group: "Account", items: [{ label: "Billing", icon: Receipt, to: `${base}/billing` }] },
  ];
}
