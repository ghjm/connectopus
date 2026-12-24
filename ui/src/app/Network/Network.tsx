import * as React from 'react';
import { Skeleton, PageSection } from '@patternfly/react-core';
import { useQuery } from 'urql';
import { useEffect, useMemo, useRef, useState } from 'react';
import Cytoscape from 'cytoscape';
import CytoscapeComponent from 'react-cytoscapejs';
import nodeImage from '@app/images/node.png';
import equal from 'fast-deep-equal/react';
import cola from 'cytoscape-cola';

// eslint-disable-next-line react-hooks/rules-of-hooks -- Cytoscape extension registration
Cytoscape.use(cola);

const statusQuery = `{
  status {
    addr
    nodes {
      name
      addr
      connections {
        subnet
        cost
      }
    }
  }
}`;

const stylesheet = [
  {
    selector: 'node',
    style: {
      width: 10,
      height: 10,
      'background-fit': 'contain',
      label: 'data(label)',
    },
  },
  {
    selector: 'node[type="node"]',
    style: {
      'background-image': nodeImage,
    },
  },
  {
    selector: 'node[type="resource"]',
    style: {
      width: 5,
      height: 5,
    },
  },
  {
    selector: 'node[label]',
    style: {
      'text-valign': 'bottom',
      'text-halign': 'center',
      'font-size': 5,
    },
  },
  {
    selector: 'edge',
    style: {
      width: 1,
      'source-label': 'data(label)',
      'source-text-offset': '15',
      'line-color': 'darkgrey',
      'font-size': 3,
      'target-arrow-shape': 'triangle',
    },
  },
];

interface IStatusData {
  status: {
    addr: string;
    nodes: Array<{
      name: string;
      addr: string;
      connections: Array<{ subnet: string; cost: number }>;
    }>;
  };
}

const buildElements = (data: IStatusData | undefined): Record<string, unknown>[] => {
  if (data === undefined) {
    return [];
  }
  const nodes: Record<string, Array<{ addr: string; cost: number }>> = {};
  const nodeNames: Record<string, string> = {};
  for (const node of data.status.nodes) {
    nodeNames[node.addr] = node.name;
    nodes[node.addr] = node.connections.map((conn) => ({
      addr: conn.subnet.replace(/\/128$/, ''),
      cost: conn.cost,
    }));
  }
  const nodeName = (addr: string) => {
    const name = nodeNames[addr];
    if (name === undefined) {
      return `[${addr}]`;
    }
    return `${name} [${addr}]`;
  };
  const curMyNode = data.status.addr;
  const elements: Record<string, unknown>[] = [];
  for (const node in nodes) {
    elements.push({
      data: { id: node, label: nodeName(node), group: node, type: 'node' },
      selected: node === curMyNode,
    });
  }
  for (const node in nodes) {
    for (const connNode of nodes[node]) {
      let edgeLength = 50;
      if (nodes[connNode.addr] === undefined) {
        edgeLength = 25;
        elements.push({ data: { id: connNode.addr, label: nodeName(connNode.addr), group: node, type: 'resource' } });
      }
      const edgeLabel = connNode.cost === 1.0 ? '' : `cost: ${connNode.cost}`;
      elements.push({
        data: {
          id: `${node}-${connNode.addr}`,
          source: node,
          target: connNode.addr,
          label: edgeLabel,
          edgeLength,
        },
      });
    }
  }
  return elements;
};

const Network: React.FunctionComponent = () => {
  const [graphKey, setGraphKey] = useState(0);
  const [result, reexecuteQuery] = useQuery<IStatusData>({
    query: statusQuery,
  });
  useEffect(() => {
    if (result.fetching) return;
    const timerId = setTimeout(() => {
      reexecuteQuery({ requestPolicy: 'network-only' });
    }, 1000);
    return () => clearTimeout(timerId);
  }, [result.fetching, reexecuteQuery]);
  useEffect(() => {
    const handleResize = () => setGraphKey((key) => key + 1);
    window.addEventListener('resize', handleResize);
    return () => window.removeEventListener('resize', handleResize);
  }, []);

  const newElements = useMemo(() => buildElements(result.data), [result.data]);
  const elementsRef = useRef(newElements);
  if (!equal(elementsRef.current, newElements)) {
    elementsRef.current = newElements;
  }
  const elements = elementsRef.current;
  const layout = useMemo(
    () => ({
      name: 'cola',
      animate: false,
      fit: true,
      edgeLength: (edge) => edge.data().edgeLength,
    }),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- recreate layout so react-cytoscapejs reruns it on element changes
    [elements],
  );

  if (result.fetching && result.data === undefined) {
    return (
      <PageSection isFilled>
        <br />
        <Skeleton />
        <br />
        <Skeleton />
        <br />
        <Skeleton />
      </PageSection>
    );
  }
  if (result.error) {
    return (
      <PageSection isFilled>
        <p>{JSON.stringify(result.error)}</p>
      </PageSection>
    );
  }
  return (
    <PageSection
      isFilled
      padding={{ default: 'noPadding' }}
      style={{
        height: '100%',
        display: 'flex',
        flexDirection: 'column',
        minHeight: 'calc(100vh - 120px)', // Account for masthead and any padding
      }}
    >
      <div
        style={{
          width: '100%',
          height: '100%',
          flex: 1,
          minHeight: 'calc(100vh - 120px)', // Make the graph container taller
        }}
      >
        <CytoscapeComponent
          key={graphKey}
          elements={elements}
          userPanningEnabled={false}
          userZoomingEnabled={false}
          boxSelectionEnabled={false}
          autoungrabify={true}
          autounselectify={true}
          layout={layout}
          autoFit={true}
          style={{ width: '100%', height: '100%', minHeight: 'calc(100vh - 120px)' }}
          stylesheet={stylesheet}
        />
      </div>
    </PageSection>
  );
};

export { Network };
